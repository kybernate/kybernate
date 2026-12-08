package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/build"
	"github.com/kybernate/kybernate/internal/gateway/demand"
	"github.com/kybernate/kybernate/internal/gateway/metrics"
	"github.com/kybernate/kybernate/internal/gateway/proxy"
	"github.com/kybernate/kybernate/internal/gateway/router"
	"github.com/kybernate/kybernate/internal/registry"
)

// Controller reconciles Models: it builds an image on every node of a
// model that needs one, keeps the planned standbys per node, ends idle
// replicas, tells the router about the replicas and writes the status.
type Controller struct {
	Client    client.Client
	Router    *router.Router
	Activator *Activator
	Log       *slog.Logger
	// Builder warms up build pods and writes their images.
	Builder *build.Builder
	// StatsInterval is how often the statistics are written to the status
	// at most, one minute by default.
	StatsInterval time.Duration
	// Registry, if set, holds images of models: nodes with the profile of a
	// node that built an image fetch it instead of building.
	Registry *registry.Client

	ctx    context.Context
	mu     sync.Mutex
	builds map[buildKey]string
	failed map[buildKey]*buildFailure
	wrote  map[types.NamespacedName]time.Time
	events chan event.GenericEvent
	// The registry, see registry.go.
	fetches  map[buildKey]*fetchState
	resolved map[string]resolved
	pruned   map[types.NamespacedName]time.Time
	// missing records since when the image of a node is missing from its
	// GPUNode, see imageGone.
	missing map[buildKey]missingImage
}

// missingImage is an image a node no longer lists, and since when.
type missingImage struct {
	image string
	since time.Time
}

// imageGoneGrace is how long the image of a node may be missing from its
// GPUNode before it counts as gone. The node agent lists its images at least
// every minute, and a fresh image may not be listed yet.
var imageGoneGrace = 2 * time.Minute

// buildKey is the build of a model on one node.
type buildKey struct {
	model types.NamespacedName
	node  string
}

// buildFailure is a failed build of a generation of a model. It is tried
// again after a backoff, because builds also fail for passing reasons such
// as a slow API server.
type buildFailure struct {
	generation int64
	count      int
	retry      time.Time
}

// buildBackoff is the wait before the first retry of a failed build; it
// doubles up to 30 minutes.
var buildBackoff = time.Minute

// failedPodTTL is how long pods that ended stay for their logs.
const failedPodTTL = 10 * time.Minute

// SetupWithManager registers the controller.
func (c *Controller) SetupWithManager(ctx context.Context, mgr ctrl.Manager) error {
	c.ctx = ctx
	c.builds, c.failed, c.wrote = map[buildKey]string{}, map[buildKey]*buildFailure{}, map[types.NamespacedName]time.Time{}
	c.events = make(chan event.GenericEvent, 256)
	c.Activator.OnDone = c.Poke
	c.Router.Demand = func(key types.NamespacedName, first bool) {
		kind := taskMore
		if first {
			kind = taskFirst
		}
		c.Activator.Schedule(ctx, key, kind)
	}
	toModel := func(_ context.Context, o client.Object) []reconcile.Request {
		name := o.GetLabels()[LabelModel]
		if name == "" {
			return nil
		}
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}}}
	}
	workloadToModel := func(ctx context.Context, o client.Object) []reconcile.Request {
		p := &corev1.Pod{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(o), p); err != nil {
			return nil
		}
		return toModel(ctx, p)
	}
	// Any model may run on any node; GPUNodes change about once a minute.
	nodeToModels := func(ctx context.Context, o client.Object) []reconcile.Request {
		ms := &v1alpha1.ModelList{}
		if err := c.Client.List(ctx, ms); err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, m := range ms.Items {
			out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&m)})
		}
		return out
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("model").
		For(&v1alpha1.Model{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(toModel)).
		Watches(&v1alpha1.GPUWorkload{}, handler.EnqueueRequestsFromMapFunc(workloadToModel)).
		Watches(&v1alpha1.GPUNode{}, handler.EnqueueRequestsFromMapFunc(nodeToModels)).
		WatchesRawSource(source.Channel(c.events, &handler.EnqueueRequestForObject{})).
		Complete(c)
}

// Poke reconciles a model soon.
func (c *Controller) Poke(key types.NamespacedName) {
	m := &v1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	select {
	case c.events <- event.GenericEvent{Object: m}:
	default:
	}
}

// Reconcile implements reconcile.Reconciler.
func (c *Controller) Reconcile(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
	m := &v1alpha1.Model{}
	if err := c.Client.Get(ctx, req.NamespacedName, m); err != nil {
		if apierrors.IsNotFound(err) {
			c.Router.RemoveModel(req.NamespacedName)
			c.forgetModel(req.NamespacedName)
			return reconcile.Result{}, nil
		}
		return reconcile.Result{}, err
	}
	if m.DeletionTimestamp != nil {
		c.Router.RemoveModel(req.NamespacedName)
		return reconcile.Result{}, nil
	}
	orig := m.DeepCopy()
	key := req.NamespacedName
	if err := validate(m); err != nil {
		m.Status.Phase, m.Status.Message = v1alpha1.ModelFailed, err.Error()
		return reconcile.Result{}, c.writeStatus(ctx, orig, m)
	}
	hash := templateHash(m)
	m.Status.TemplateHash = hash
	m.Status.GPUCount = gpuCount(&m.Spec.Template)
	pods := &corev1.PodList{}
	if err := c.Client.List(ctx, pods, client.InNamespace(m.Namespace), client.MatchingLabels{LabelModel: m.Name}); err != nil {
		return reconcile.Result{}, err
	}
	nodes, err := placement(ctx, c.Client, m)
	if err != nil {
		return reconcile.Result{}, err
	}
	c.syncNodes(m, nodes, pods.Items)
	want := c.buildNodes(m, nodes, pods.Items)
	for i := range m.Status.Nodes {
		ns := &m.Status.Nodes[i]
		c.reconcileBuild(ctx, m, hash, ns, unavailable(nodes, ns.Name), want[ns.Name], pods.Items)
	}
	summarize(m, nodes)
	c.pruneRegistry(m, hash)
	hasImage := len(imageNodes(m)) > 0

	var eps []router.Endpoint
	for i := range pods.Items {
		p := &pods.Items[i]
		if roleOf(p) == v1alpha1.RoleReplica && !podGone(p) {
			eps = append(eps, router.Endpoint{Pod: p.Name, Node: p.Spec.NodeName, Addr: podAddr(p, port(m)), Ready: podReady(p)})
		}
	}
	if created := c.Router.SetModel(router.ModelConfig{
		Key: key, Created: m.CreationTimestamp.Time, Names: servedNames(m),
		PerReplica: int(max(m.Spec.RequestsPerReplica, 1)), MaxReplicas: int(max(m.Spec.MaxReplicas, 1)),
		MaxQueue: int(m.Spec.MaxQueue), QueueTimeout: m.Spec.QueueTimeout.Duration, IdleAfter: m.Spec.IdleAfter.Duration,
		HasImage: hasImage,
	}, eps); created {
		c.Router.WithStats(key, func(s *demand.Stats) { s.Load(m.Status.Stats, time.Now()) })
	}
	// An action changes the model; the status follows in the next round.
	if c.handleAction(ctx, m, pods.Items, nodes) {
		return reconcile.Result{RequeueAfter: 100 * time.Millisecond}, nil
	}

	if hasImage {
		c.resumeStrandedReplicas(ctx, m, pods.Items)
		c.reconcileStandbys(ctx, m, pods.Items)
		c.endIdle(ctx, m, false)
		c.keepMinReplicas(m, pods.Items)
		if need, first := c.Router.NeedsReplica(key); need {
			kind := taskMore
			if first {
				kind = taskFirst
			}
			c.Activator.Schedule(c.ctx, key, kind)
		}
	}
	c.fillStatus(ctx, m, pods.Items)
	if err := c.writeStatus(ctx, orig, m); err != nil {
		if apierrors.IsConflict(err) {
			return reconcile.Result{RequeueAfter: time.Second}, nil
		}
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
}

// unavailable is why a node of the placement takes no new pods, "not in the
// placement" for nodes outside it, or "".
func unavailable(nodes []placed, node string) string {
	for _, n := range nodes {
		if n.Name == node {
			return n.Unavailable
		}
	}
	return "the node is no longer in the placement of the model"
}

// syncNodes keeps an entry in the status for every node of the placement
// and for every other node that still has pods of the model.
func (c *Controller) syncNodes(m *v1alpha1.Model, nodes []placed, pods []corev1.Pod) {
	keep := map[string]bool{}
	for _, n := range nodes {
		keep[n.Name] = true
	}
	for i := range pods {
		if !podGone(&pods[i]) && pods[i].Spec.NodeName != "" {
			keep[pods[i].Spec.NodeName] = true
		}
	}
	m.Status.Nodes = slices.DeleteFunc(m.Status.Nodes, func(ns v1alpha1.ModelNode) bool { return !keep[ns.Name] })
	for name := range keep {
		if nodeStatus(m, name) == nil {
			m.Status.Nodes = append(m.Status.Nodes, v1alpha1.ModelNode{Name: name, Phase: v1alpha1.ModelPending})
		}
	}
	slices.SortFunc(m.Status.Nodes, func(a, b v1alpha1.ModelNode) int { return strings.Compare(a.Name, b.Name) })
}

// buildNodes are the nodes that should have an image of the current
// template: with Everywhere all available ones; with OnDemand those that had
// an image or a build, those the scheduler chose, and one node while no
// node has an image.
func (c *Controller) buildNodes(m *v1alpha1.Model, nodes []placed, pods []corev1.Pod) map[string]bool {
	key := client.ObjectKeyFromObject(m)
	want := map[string]bool{}
	some := false
	for _, n := range nodes {
		if n.Unavailable != "" {
			continue
		}
		ns := nodeStatus(m, n.Name)
		switch {
		case m.Spec.Placement.Images == v1alpha1.ImagesEverywhere,
			ns != nil && ns.Image != "",
			c.Activator.BuildWanted(key, n.Name):
			want[n.Name] = true
		}
		for i := range pods {
			if roleOf(&pods[i]) == v1alpha1.RoleBuild && pods[i].Spec.NodeName == n.Name && !podGone(&pods[i]) {
				want[n.Name] = true
			}
		}
		some = some || want[n.Name]
	}
	if !some {
		if n := firstBuildNode(nodes); n != "" {
			want[n] = true
		}
	}
	return want
}

// firstBuildNode is the available node with the most free pool GPUs.
func firstBuildNode(nodes []placed) string {
	best := -1
	for i, n := range nodes {
		if n.Unavailable == "" && (best < 0 || n.Free > nodes[best].Free) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return nodes[best].Name
}

// summarize sets the phase and message of the model from its nodes.
func summarize(m *v1alpha1.Model, nodes []placed) {
	var building, failed *v1alpha1.ModelNode
	for i := range m.Status.Nodes {
		ns := &m.Status.Nodes[i]
		switch ns.Phase {
		case v1alpha1.ModelReady:
			if m.Status.Phase != v1alpha1.ModelReady {
				m.Status.Phase, m.Status.Message = v1alpha1.ModelReady, ""
			}
			return
		case v1alpha1.ModelBuilding:
			building = ns
		case v1alpha1.ModelFailed:
			failed = ns
		}
	}
	switch {
	case building != nil:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelBuilding, building.Name+": "+building.Message
	case failed != nil:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelFailed, failed.Name+": "+failed.Message
	case len(nodes) == 0:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelUnavailable, "no node of the placement has a Kybernate pool with enough GPUs"
	default:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelPending, ""
		var why []string
		for _, n := range nodes {
			if n.Unavailable != "" {
				why = append(why, n.Name+": "+n.Unavailable)
			}
		}
		if len(why) == len(nodes) {
			m.Status.Phase, m.Status.Message = v1alpha1.ModelUnavailable, strings.Join(why, "; ")
		}
	}
}

// reconcileBuild keeps the image of one node: it records the image once a
// build is done, starts a build when the node should have an image of the
// current template, and ends pods of older templates on the node.
func (c *Controller) reconcileBuild(ctx context.Context, m *v1alpha1.Model, hash string, ns *v1alpha1.ModelNode, why string, want bool, pods []corev1.Pod) {
	key := client.ObjectKeyFromObject(m)
	bk := buildKey{key, ns.Name}
	defer func() {
		// A node that takes no new pods keeps its image for later.
		if why != "" && ns.Phase != v1alpha1.ModelBuilding {
			ns.Phase, ns.Message = v1alpha1.ModelUnavailable, why
		}
	}()
	if ns.Image != "" && c.imageGone(ctx, bk, ns.Image) {
		// The node agent deleted it, for example because it is stale after
		// an update of the driver; the node builds or fetches again.
		c.Log.Info("the image is gone from the node", "model", key.String(), "node", ns.Name, "image", ns.Image)
		ns.Image, ns.TemplateHash, ns.ImageSource = "", "", ""
		ns.Phase, ns.Message = v1alpha1.ModelPending, "the image is gone from the node"
	}
	if ns.Image != "" && ns.TemplateHash == hash {
		ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		c.Activator.BuildDone(key, ns.Name)
		// Pods of older templates on the node go.
		for i := range pods {
			p := &pods[i]
			if p.Spec.NodeName == ns.Name && p.Labels[LabelTemplateHash] != hash && !podGone(p) && (roleOf(p) != v1alpha1.RoleReplica || !podReady(p)) {
				_ = c.Client.Delete(ctx, p)
			}
		}
		return
	}
	if ns.Image != "" {
		// Replicas start from the older image until the new one is ready.
		ns.Phase = v1alpha1.ModelReady
	}
	c.mu.Lock()
	failed := c.failed[bk]
	running := c.builds[bk]
	c.mu.Unlock()
	if failed != nil && failed.generation == m.Generation && time.Now().Before(failed.retry) {
		return
	}
	// The image may be written although its record in the status was lost,
	// for example when the API server timed out: take it over.
	if running == "" && c.adoptImage(ctx, m, hash, ns) {
		return
	}
	var buildPod *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleBuild && p.Spec.NodeName == ns.Name && p.Labels[LabelTemplateHash] == hash && !podGone(p) {
			buildPod = p
		}
	}
	if buildPod == nil {
		if !want || why != "" {
			if ns.Image == "" && ns.Phase != v1alpha1.ModelFailed {
				ns.Phase, ns.Message = v1alpha1.ModelPending, ""
			}
			return
		}
		if c.fetchOrWait(ctx, m, hash, ns) {
			return
		}
		if ns.Image == "" {
			ns.Phase, ns.Message = v1alpha1.ModelBuilding, "waiting for GPUs for the build"
		} else {
			ns.Message = "waiting for GPUs to build the image of the new template"
		}
		c.Activator.Enqueue(c.ctx, ns.Name, key, taskBuild)
		return
	}
	if ns.Image == "" {
		ns.Phase = v1alpha1.ModelBuilding
	}
	ns.Message = "building the image in pod " + buildPod.Name
	if running == buildPod.Name {
		return
	}
	c.mu.Lock()
	c.builds[bk] = buildPod.Name
	c.mu.Unlock()
	go c.build(m.DeepCopy(), hash, ns.Name, buildPod.Name)
}

// build runs the warm-up and writes the image of the build pod on a node.
func (c *Controller) build(m *v1alpha1.Model, hash, node, pod string) {
	key := client.ObjectKeyFromObject(m)
	bk := buildKey{key, node}
	ctx, cancel := context.WithTimeout(c.ctx, 90*time.Minute)
	defer cancel()
	b := m.Spec.Build
	o := build.Options{
		Namespace: m.Namespace, Pod: pod, Port: int(port(m)),
		Output: int(max(b.OutputTokens, 1)), Requests: int(max(b.Requests, 1)), Concurrency: int(max(b.Concurrency, 1)),
		SkipWarmUp: b.Disabled,
	}
	for _, n := range b.InputTokens {
		o.Inputs = append(o.Inputs, int(n))
	}
	if len(o.Inputs) == 0 {
		o.Inputs = []int{128, 1024, 4096}
	}
	start := time.Now()
	res, err := c.Builder.Build(ctx, o)
	defer func() {
		c.mu.Lock()
		delete(c.builds, bk)
		c.mu.Unlock()
		c.Poke(key)
	}()
	if err != nil {
		c.Log.Warn("build failed", "model", key.String(), "node", node, "pod", pod, "error", err)
		c.mu.Lock()
		f := c.failed[bk]
		if f == nil || f.generation != m.Generation {
			f = &buildFailure{generation: m.Generation}
			c.failed[bk] = f
		}
		f.count++
		f.retry = time.Now().Add(min(buildBackoff<<min(f.count-1, 5), 30*time.Minute))
		c.mu.Unlock()
	} else {
		c.Log.Info("image built", "model", key.String(), "node", node, "image", res.Image, "warmUpSeconds", int(res.WarmUp.Seconds()), "parkSeconds", res.ParkSeconds)
		c.Router.WithStats(key, func(s *demand.Stats) { s.Built(node, time.Since(start).Seconds()) })
	}
	if perr := retry.OnError(apiBackoff, func(err error) bool { return transient(err) || apierrors.IsConflict(err) }, func() error {
		cur := &v1alpha1.Model{}
		if err := c.Client.Get(c.ctx, key, cur); err != nil {
			return err
		}
		orig := cur.DeepCopy()
		ns := nodeStatus(cur, node)
		if ns == nil {
			cur.Status.Nodes = append(cur.Status.Nodes, v1alpha1.ModelNode{Name: node})
			ns = &cur.Status.Nodes[len(cur.Status.Nodes)-1]
		}
		if err != nil {
			if ns.Image == "" {
				ns.Phase = v1alpha1.ModelFailed
			}
			ns.Message = "build failed: " + err.Error()
		} else {
			ns.Image, ns.TemplateHash, ns.ImageSource = pod, hash, v1alpha1.ImageFromBuild
			ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		}
		return c.Client.Status().Patch(c.ctx, cur, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
	}); perr != nil && !apierrors.IsNotFound(perr) {
		c.Log.Warn("writing the build result failed", "model", key.String(), "node", node, "error", perr)
	}
	// The image stays; the build pod holds no GPU any more but goes.
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: m.Namespace, Name: pod}}
	_ = c.Client.Delete(c.ctx, p)
}

// adoptImage records a kept image of the current template on the node as
// the node's image, and reports whether it did.
func (c *Controller) adoptImage(ctx context.Context, m *v1alpha1.Model, hash string, ns *v1alpha1.ModelNode) bool {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: ns.Name}, n); err != nil {
		return false
	}
	name := buildPodName(m, hash, ns.Name)
	for _, img := range n.Status.Images {
		if img.Namespace != m.Namespace || img.Pod != name || !img.Kept {
			continue
		}
		// A build pod of that name still running is not done yet.
		p := &corev1.Pod{}
		if err := c.Client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, p); err == nil && !podGone(p) {
			return false
		}
		c.Log.Info("taking over the image of the current template", "model", m.Namespace+"/"+m.Name, "node", ns.Name, "image", name, "fetched", img.Registry != nil && img.Registry.Fetched)
		ns.Image, ns.TemplateHash, ns.ImageSource = name, hash, v1alpha1.ImageFromBuild
		if img.Registry != nil && img.Registry.Fetched {
			ns.ImageSource = v1alpha1.ImageFromRegistry
			c.fetched(ctx, m, ns.Name, img)
		}
		ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		c.mu.Lock()
		delete(c.failed, buildKey{client.ObjectKeyFromObject(m), ns.Name})
		c.mu.Unlock()
		return true
	}
	return false
}

// imageGone reports whether the image of a build has been missing from the
// GPUNode of its node for longer than imageGoneGrace.
func (c *Controller) imageGone(ctx context.Context, bk buildKey, image string) bool {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: bk.node}, n); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, img := range n.Status.Images {
		if img.Namespace == bk.model.Namespace && img.Pod == image {
			delete(c.missing, bk)
			return false
		}
	}
	if c.missing == nil {
		c.missing = map[buildKey]missingImage{}
	}
	now := time.Now()
	if mi, ok := c.missing[bk]; !ok || mi.image != image {
		c.missing[bk] = missingImage{image: image, since: now}
	}
	if now.Sub(c.missing[bk].since) < imageGoneGrace {
		return false
	}
	delete(c.missing, bk)
	return true
}

// transient reports errors of the API server worth retrying.
func transient(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || strings.Contains(err.Error(), "request timed out")
}

// resumeStrandedReplicas sets replicas back to Running whose start was cut
// short, for example by a timeout of the API server after the standby had
// become a replica but before it was told to resume.
func (c *Controller) resumeStrandedReplicas(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	for i := range pods {
		p := &pods[i]
		if roleOf(p) != v1alpha1.RoleReplica || podGone(p) || time.Since(p.CreationTimestamp.Time) < time.Minute {
			continue
		}
		w := &v1alpha1.GPUWorkload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err != nil {
			continue
		}
		if w.Spec.State == v1alpha1.WorkloadSuspended && w.Status.Phase == v1alpha1.PhaseSuspended {
			c.Log.Info("resuming a replica whose start was cut short", "model", m.Namespace+"/"+m.Name, "pod", p.Name)
			patch := client.MergeFrom(w.DeepCopy())
			w.Spec.State = v1alpha1.WorkloadRunning
			_ = c.Client.Patch(ctx, w, patch)
			continue
		}
		// A replica that did not become ready and that no start waits for
		// ends; the next request starts the model again.
		if !podReady(p) && time.Since(p.CreationTimestamp.Time) > stuckReplica && !c.Activator.Starting(p.Namespace, p.Name) {
			c.Log.Info("ending a replica that did not become ready", "model", m.Namespace+"/"+m.Name, "pod", p.Name, "phase", w.Status.Phase)
			_ = c.Client.Delete(ctx, p)
		}
	}
}

// stuckReplica is how long a replica may stay unready without a start
// waiting for it.
var stuckReplica = 5 * time.Minute

// reconcileStandbys asks for more standbys or deletes extra ones, on every
// node.
func (c *Controller) reconcileStandbys(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	standbys := map[string][]*corev1.Pod{}
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleStandby && !podGone(p) {
			standbys[p.Spec.NodeName] = append(standbys[p.Spec.NodeName], p)
		}
		// Pods that ended are cleaned up after a while, so that their logs
		// can be read.
		if p.DeletionTimestamp == nil && (p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded) &&
			roleOf(p) != v1alpha1.RoleBuild && time.Since(p.CreationTimestamp.Time) > failedPodTTL {
			_ = c.Client.Delete(ctx, p)
		}
	}
	for _, ns := range m.Status.Nodes {
		var have []*corev1.Pod
		for _, p := range standbys[ns.Name] {
			if p.Labels[LabelTemplateHash] == ns.TemplateHash {
				have = append(have, p)
			}
		}
		want := int(wantStandby(m, ns.Name))
		switch {
		case len(have) < want:
			c.Activator.Enqueue(c.ctx, ns.Name, client.ObjectKeyFromObject(m), taskStandby)
		case len(have) > want:
			// The newest go first, but only standbys older than a minute: the
			// cache may still show a standby that just became a replica.
			sort.Slice(have, func(i, j int) bool {
				return have[j].CreationTimestamp.Before(&have[i].CreationTimestamp)
			})
			for _, p := range have[:len(have)-want] {
				if time.Since(p.CreationTimestamp.Time) < time.Minute {
					continue
				}
				c.Log.Info("deleting a standby beyond the plan", "model", m.Namespace+"/"+m.Name, "node", ns.Name, "pod", p.Name)
				_ = c.Client.Delete(ctx, p)
			}
		}
	}
}

// endIdle ends replicas without requests for IdleAfter, or all idle ones
// when now is set, down to MinReplicas. It returns the ended pods.
func (c *Controller) endIdle(ctx context.Context, m *v1alpha1.Model, now bool) []string {
	idle := m.Spec.IdleAfter.Duration
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	u, ok := c.Router.Usage(client.ObjectKeyFromObject(m))
	if !ok || u.Queued > 0 {
		return nil
	}
	serving := 0
	for _, p := range u.Pods {
		if p.Ready && !p.Draining {
			serving++
		}
	}
	// The least recently used go first.
	pods := slices.Clone(u.Pods)
	slices.SortFunc(pods, func(a, b router.Usage) int { return a.LastUsed.Compare(b.LastUsed) })
	var ended []string
	for _, p := range pods {
		if serving <= int(m.Spec.MinReplicas) {
			break
		}
		if !p.Ready || p.Draining || p.Inflight > 0 || (!now && time.Since(p.LastUsed) <= idle) {
			continue
		}
		c.Log.Info("ending an idle replica", "model", m.Namespace+"/"+m.Name, "pod", p.Pod, "idle", time.Since(p.LastUsed).Round(time.Second))
		if err := c.Activator.end(ctx, client.ObjectKeyFromObject(m), p.Pod); err != nil {
			c.Log.Warn("ending an idle replica failed", "pod", p.Pod, "error", err)
			continue
		}
		serving--
		ended = append(ended, p.Pod)
	}
	return ended
}

// keepMinReplicas starts a replica when fewer than MinReplicas run or start.
func (c *Controller) keepMinReplicas(m *v1alpha1.Model, pods []corev1.Pod) {
	want := int(min(m.Spec.MinReplicas, max(m.Spec.MaxReplicas, 1)))
	if want == 0 {
		return
	}
	have, ready := 0, 0
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleReplica && !podGone(p) {
			have++
			if podReady(p) {
				ready++
			}
		}
	}
	if have < want {
		c.Activator.Force(c.ctx, client.ObjectKeyFromObject(m), ready == 0)
	}
}

// fillStatus writes pods, counts and, at most every StatsInterval, the
// statistics into the status.
func (c *Controller) fillStatus(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	key := client.ObjectKeyFromObject(m)
	u, _ := c.Router.Usage(key)
	draining := map[string]bool{}
	for _, p := range u.Pods {
		draining[p.Pod] = p.Draining
	}
	m.Status.Pods = nil
	m.Status.Replicas, m.Status.Standbys, m.Status.Queued = 0, 0, int32(u.Queued)
	for i := range m.Status.Nodes {
		m.Status.Nodes[i].Replicas, m.Status.Nodes[i].Standbys = 0, 0
	}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		mp := v1alpha1.ModelPod{Name: p.Name, Node: p.Spec.NodeName, Role: roleOf(p), Ready: podReady(p), Draining: draining[p.Name]}
		w := &v1alpha1.GPUWorkload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err == nil {
			mp.Phase = w.Status.Phase
			for _, ct := range w.Status.Containers {
				mp.GPUs = append(mp.GPUs, ct.LeasedGPUs...)
			}
		}
		ns := nodeStatus(m, mp.Node)
		switch {
		case mp.Role == v1alpha1.RoleReplica && mp.Ready:
			m.Status.Replicas++
			if ns != nil {
				ns.Replicas++
			}
		case mp.Role == v1alpha1.RoleStandby && mp.Phase == v1alpha1.PhaseSuspended:
			m.Status.Standbys++
			if ns != nil {
				ns.Standbys++
			}
		}
		m.Status.Pods = append(m.Status.Pods, mp)
	}
	slices.SortFunc(m.Status.Pods, func(a, b v1alpha1.ModelPod) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	interval := c.StatsInterval
	if interval <= 0 {
		interval = time.Minute
	}
	c.mu.Lock()
	last := c.wrote[key]
	c.mu.Unlock()
	if time.Since(last) >= interval {
		c.Router.WithStats(key, func(s *demand.Stats) {
			s.Tick(time.Now())
			if s.Changed() || m.Status.Stats.UpdateTime == nil {
				m.Status.Stats = s.Export(time.Now())
			}
		})
		c.mu.Lock()
		c.wrote[key] = time.Now()
		c.mu.Unlock()
	}
	var msgs []string
	if names := c.Router.Conflicts(key); len(names) > 0 {
		msgs = append(msgs, fmt.Sprintf("an older model serves %s; requests for it go there", strings.Join(names, ", ")))
	}
	if msg := c.Activator.LastError(key); msg != "" {
		msgs = append(msgs, "starting a replica failed, retrying later: "+msg)
	}
	if m.Status.Phase == v1alpha1.ModelReady {
		m.Status.Message = strings.Join(msgs, "; ")
	}
	if m.Status.Phase == v1alpha1.ModelReady && m.Status.Replicas == 0 && u.Queued > 0 && len(imageNodes(m)) > 0 {
		if c.Activator.NoRoom(client.ObjectKeyFromObject(m)) {
			msgs = append(msgs, "no node of the model has room for a replica now")
			m.Status.Message = strings.Join(msgs, "; ")
		}
	}
	m.Status.ObservedGeneration = m.Generation
}

// writeStatus writes the status if it changed. The lists of the status are
// written whole, so the write fails on a conflict instead of undoing what a
// build or the planner wrote meanwhile.
func (c *Controller) writeStatus(ctx context.Context, orig, m *v1alpha1.Model) error {
	if equality.Semantic.DeepEqual(orig.Status, m.Status) {
		return nil
	}
	return client.IgnoreNotFound(c.Client.Status().Patch(ctx, m, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})))
}

// Handler returns the HTTP handler of the proxy.
func Handler(r *router.Router, log *slog.Logger, metrics *metrics.Metrics, maxBody, maxBodyInFlight int64) http.Handler {
	return &proxy.Proxy{Router: r, Log: log, Metrics: metrics, MaxBody: maxBody, MaxBodyInFlight: maxBodyInFlight}
}
