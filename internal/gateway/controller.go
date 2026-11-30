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
)

// Controller reconciles Models: it builds their images, keeps the planned
// standbys, ends idle replicas, tells the router about the replicas and
// writes the status.
type Controller struct {
	Client    client.Client
	Router    *Router
	Activator *Activator
	Log       *slog.Logger
	// Builder warms up build pods and writes their images.
	Builder *build.Builder
	// StatsInterval is how often the statistics are written to the status
	// at most, one minute by default.
	StatsInterval time.Duration

	ctx    context.Context
	mu     sync.Mutex
	builds map[types.NamespacedName]string
	failed map[types.NamespacedName]*buildFailure
	wrote  map[types.NamespacedName]time.Time
	events chan event.GenericEvent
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
	c.builds, c.failed, c.wrote = map[types.NamespacedName]string{}, map[types.NamespacedName]*buildFailure{}, map[types.NamespacedName]time.Time{}
	c.events = make(chan event.GenericEvent, 256)
	c.Activator.OnDone = c.Poke
	c.Router.Demand = func(key types.NamespacedName, first bool) {
		u, ok := c.Router.Usage(key)
		if !ok {
			return
		}
		kind := taskMore
		if first {
			kind = taskFirst
		}
		c.Activator.Enqueue(ctx, u.Node, key, kind)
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
	nodeToModels := func(ctx context.Context, o client.Object) []reconcile.Request {
		ms := &v1alpha1.ModelList{}
		if err := c.Client.List(ctx, ms); err != nil {
			return nil
		}
		var out []reconcile.Request
		for _, m := range ms.Items {
			if m.Spec.NodeName == o.GetName() {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&m)})
			}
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
	m.Status.GPUCount = gpuCount(&m.Spec.Template)
	pods := &corev1.PodList{}
	if err := c.Client.List(ctx, pods, client.InNamespace(m.Namespace), client.MatchingLabels{LabelModel: m.Name}); err != nil {
		return reconcile.Result{}, err
	}

	c.reconcileBuild(ctx, m, hash, pods.Items)
	hasImage := m.Status.Image != "" && m.Status.Phase == v1alpha1.ModelReady

	var eps []Endpoint
	for i := range pods.Items {
		p := &pods.Items[i]
		if roleOf(p) == v1alpha1.RoleReplica && !podGone(p) {
			eps = append(eps, Endpoint{Pod: p.Name, Addr: podAddr(p, port(m)), Ready: podReady(p)})
		}
	}
	if created := c.Router.SetModel(ModelConfig{
		Key: key, Created: m.CreationTimestamp.Time, Node: m.Spec.NodeName, Names: servedNames(m),
		PerReplica: int(max(m.Spec.RequestsPerReplica, 1)), MaxReplicas: int(max(m.Spec.MaxReplicas, 1)),
		MaxQueue: int(m.Spec.MaxQueue), QueueTimeout: m.Spec.QueueTimeout.Duration, IdleAfter: m.Spec.IdleAfter.Duration,
		HasImage: hasImage,
	}, eps); created {
		c.Router.withStats(key, func(s *stats) { s.load(m.Status.Stats, time.Now()) })
	}

	if hasImage {
		c.resumeStrandedReplicas(ctx, m, pods.Items)
		c.reconcileStandbys(ctx, m, pods.Items)
		c.endIdle(ctx, m, pods.Items)
		if need, first := c.Router.NeedsReplica(key); need {
			kind := taskMore
			if first {
				kind = taskFirst
			}
			c.Activator.Enqueue(c.ctx, m.Spec.NodeName, key, kind)
		}
	}
	c.fillStatus(ctx, m, pods.Items)
	if err := c.writeStatus(ctx, orig, m); err != nil {
		return reconcile.Result{}, err
	}
	return reconcile.Result{RequeueAfter: 10 * time.Second}, nil
}

// reconcileBuild starts a build when the model has no image of its current
// template, and records the image once the build is done.
func (c *Controller) reconcileBuild(ctx context.Context, m *v1alpha1.Model, hash string, pods []corev1.Pod) {
	key := client.ObjectKeyFromObject(m)
	if m.Status.TemplateHash == hash && m.Status.Image != "" {
		if m.Status.Phase != v1alpha1.ModelReady {
			m.Status.Phase, m.Status.Message = v1alpha1.ModelReady, ""
		}
		// Pods of older templates go.
		for i := range pods {
			p := &pods[i]
			if p.Labels[LabelTemplateHash] != hash && !podGone(p) && (roleOf(p) != v1alpha1.RoleReplica || !podReady(p)) {
				_ = c.Client.Delete(ctx, p)
			}
		}
		return
	}
	c.mu.Lock()
	failed := c.failed[key]
	running := c.builds[key]
	c.mu.Unlock()
	if failed != nil && failed.generation == m.Generation && time.Now().Before(failed.retry) {
		return
	}
	// The image may be written although its record in the status was lost,
	// for example when the API server timed out: take it over.
	if running == "" && c.adoptImage(ctx, m, hash) {
		return
	}
	var buildPod *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleBuild && p.Labels[LabelTemplateHash] == hash && !podGone(p) {
			buildPod = p
		}
	}
	if m.Status.Image == "" {
		m.Status.Phase = v1alpha1.ModelBuilding
	}
	if buildPod == nil {
		if m.Status.Image == "" {
			m.Status.Message = "waiting for GPUs for the build"
		}
		c.Activator.Enqueue(c.ctx, m.Spec.NodeName, key, taskBuild)
		return
	}
	if running == buildPod.Name {
		return
	}
	c.mu.Lock()
	c.builds[key] = buildPod.Name
	c.mu.Unlock()
	if m.Status.Image == "" {
		m.Status.Message = "building the image in pod " + buildPod.Name
	}
	go c.build(m.DeepCopy(), hash, buildPod.Name)
}

// build runs the warm-up and writes the image of the build pod.
func (c *Controller) build(m *v1alpha1.Model, hash, pod string) {
	key := client.ObjectKeyFromObject(m)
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
	res, err := c.Builder.Build(ctx, o)
	defer func() {
		c.mu.Lock()
		delete(c.builds, key)
		c.mu.Unlock()
		c.Poke(key)
	}()
	cur := &v1alpha1.Model{}
	if gerr := c.Client.Get(c.ctx, key, cur); gerr != nil {
		return
	}
	patch := client.MergeFrom(cur.DeepCopy())
	if err != nil {
		c.Log.Warn("build failed", "model", key.String(), "pod", pod, "error", err)
		c.mu.Lock()
		f := c.failed[key]
		if f == nil || f.generation != m.Generation {
			f = &buildFailure{generation: m.Generation}
			c.failed[key] = f
		}
		f.count++
		f.retry = time.Now().Add(min(buildBackoff<<min(f.count-1, 5), 30*time.Minute))
		c.mu.Unlock()
		if cur.Status.Image == "" {
			cur.Status.Phase = v1alpha1.ModelFailed
		}
		cur.Status.Message = "build failed: " + err.Error()
	} else {
		c.Log.Info("image built", "model", key.String(), "image", res.Image, "warmUpSeconds", int(res.WarmUp.Seconds()), "parkSeconds", res.ParkSeconds)
		cur.Status.Image, cur.Status.TemplateHash = pod, hash
		cur.Status.Phase, cur.Status.Message = v1alpha1.ModelReady, ""
	}
	if perr := retry.OnError(apiBackoff, transient, func() error {
		return c.Client.Status().Patch(c.ctx, cur, patch)
	}); perr != nil {
		c.Log.Warn("writing the build result failed", "model", key.String(), "error", perr)
	}
	// The image stays; the build pod holds no GPU any more but goes.
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: m.Namespace, Name: pod}}
	_ = c.Client.Delete(c.ctx, p)
}

// adoptImage records a kept image of the current template on the model's
// node as the model's image, and reports whether it did.
func (c *Controller) adoptImage(ctx context.Context, m *v1alpha1.Model, hash string) bool {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: m.Spec.NodeName}, n); err != nil {
		return false
	}
	name := buildPodName(m, hash)
	for _, img := range n.Status.Images {
		if img.Namespace != m.Namespace || img.Pod != name || !img.Kept {
			continue
		}
		// A build pod of that name still running is not done yet.
		p := &corev1.Pod{}
		if err := c.Client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, p); err == nil && !podGone(p) {
			return false
		}
		c.Log.Info("taking over the image of the current template", "model", m.Namespace+"/"+m.Name, "image", name)
		m.Status.Image, m.Status.TemplateHash = name, hash
		m.Status.Phase, m.Status.Message = v1alpha1.ModelReady, ""
		c.mu.Lock()
		delete(c.failed, client.ObjectKeyFromObject(m))
		c.mu.Unlock()
		return true
	}
	return false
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

// reconcileStandbys asks for more standbys or deletes extra ones.
func (c *Controller) reconcileStandbys(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	var standbys []*corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleStandby && !podGone(p) && p.Labels[LabelTemplateHash] == m.Status.TemplateHash {
			standbys = append(standbys, p)
		}
		// Pods that ended are cleaned up after a while, so that their logs
		// can be read.
		if p.DeletionTimestamp == nil && (p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded) &&
			roleOf(p) != v1alpha1.RoleBuild && time.Since(p.CreationTimestamp.Time) > failedPodTTL {
			_ = c.Client.Delete(ctx, p)
		}
	}
	want := int(wantStandby(m))
	switch {
	case len(standbys) < want:
		c.Activator.Enqueue(c.ctx, m.Spec.NodeName, client.ObjectKeyFromObject(m), taskStandby)
	case len(standbys) > want:
		// The newest go first, but only standbys older than a minute: the
		// cache may still show a standby that just became a replica.
		sort.Slice(standbys, func(i, j int) bool {
			return standbys[j].CreationTimestamp.Before(&standbys[i].CreationTimestamp)
		})
		for _, p := range standbys[:len(standbys)-want] {
			if time.Since(p.CreationTimestamp.Time) < time.Minute {
				continue
			}
			c.Log.Info("deleting a standby beyond the plan", "model", m.Namespace+"/"+m.Name, "pod", p.Name)
			_ = c.Client.Delete(ctx, p)
		}
	}
}

// endIdle ends replicas without requests for IdleAfter.
func (c *Controller) endIdle(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	idle := m.Spec.IdleAfter.Duration
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	u, ok := c.Router.Usage(client.ObjectKeyFromObject(m))
	if !ok || u.Queued > 0 {
		return
	}
	for _, p := range u.Pods {
		if p.Ready && !p.Draining && p.Inflight == 0 && time.Since(p.LastUsed) > idle {
			c.Log.Info("ending an idle replica", "model", m.Namespace+"/"+m.Name, "pod", p.Pod, "idle", time.Since(p.LastUsed).Round(time.Second))
			if err := c.Activator.end(ctx, client.ObjectKeyFromObject(m), p.Pod); err != nil {
				c.Log.Warn("ending an idle replica failed", "pod", p.Pod, "error", err)
			}
		}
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
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		mp := v1alpha1.ModelPod{Name: p.Name, Role: roleOf(p), Ready: podReady(p), Draining: draining[p.Name]}
		w := &v1alpha1.GPUWorkload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err == nil {
			mp.Phase = w.Status.Phase
			for _, ct := range w.Status.Containers {
				mp.GPUs = append(mp.GPUs, ct.LeasedGPUs...)
			}
		}
		switch {
		case mp.Role == v1alpha1.RoleReplica && mp.Ready:
			m.Status.Replicas++
		case mp.Role == v1alpha1.RoleStandby && mp.Phase == v1alpha1.PhaseSuspended:
			m.Status.Standbys++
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
		c.Router.withStats(key, func(s *stats) {
			s.tick(time.Now())
			if s.dirty || m.Status.Stats.UpdateTime == nil {
				m.Status.Stats = s.export(time.Now())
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
	m.Status.ObservedGeneration = m.Generation
}

func (c *Controller) writeStatus(ctx context.Context, orig, m *v1alpha1.Model) error {
	if equality.Semantic.DeepEqual(orig.Status, m.Status) {
		return nil
	}
	return client.IgnoreNotFound(c.Client.Status().Patch(ctx, m, client.MergeFrom(orig)))
}

// Handler returns the HTTP handler of the proxy.
func Handler(r *Router, log *slog.Logger, metrics *Metrics, maxBody int64) http.Handler {
	return &Proxy{Router: r, Log: log, Metrics: metrics, MaxBody: maxBody}
}
