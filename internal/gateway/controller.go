package gateway

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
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
	// ModelPolicy, if set, keeps a NetworkPolicy in every namespace with
	// Models that lets only the gateway reach their pods.
	ModelPolicy *ModelPolicy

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
			c.forgetModel(ctx, req.NamespacedName)
			return reconcile.Result{}, c.dropPolicy(ctx, req.Namespace)
		}
		return reconcile.Result{}, err
	}
	if m.DeletionTimestamp != nil {
		c.Router.RemoveModel(req.NamespacedName)
		return reconcile.Result{}, nil
	}
	orig := m.DeepCopy()
	key := req.NamespacedName
	// A removed API key stops working at once, whatever fails below.
	c.Router.SetAccess(key, m.CreationTimestamp.Time, servedNames(m), keyHashes(m))
	if err := validate(m); err != nil {
		m.Status.Phase, m.Status.Message = v1alpha1.ModelFailed, err.Error()
		return reconcile.Result{}, c.writeStatus(ctx, orig, m)
	}
	if err := c.ensurePolicy(ctx, m.Namespace); err != nil {
		return reconcile.Result{}, err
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
		Key: key, Created: m.CreationTimestamp.Time, Names: servedNames(m), KeyHashes: keyHashes(m),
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

// transient reports errors of the API server worth retrying.
func transient(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || strings.Contains(err.Error(), "request timed out")
}

// Handler returns the HTTP handler of the proxy.
func Handler(r *router.Router, log *slog.Logger, metrics *metrics.Metrics, maxBody, maxBodyInFlight int64) http.Handler {
	return &proxy.Proxy{Router: r, Log: log, Metrics: metrics, MaxBody: maxBody, MaxBodyInFlight: maxBodyInFlight}
}
