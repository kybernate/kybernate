package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
	"github.com/kybernate/kybernate/internal/gateway/metrics"
	"github.com/kybernate/kybernate/internal/gateway/router"
	"github.com/kybernate/kybernate/internal/scheduler"
)

// Activator starts replicas on demand. Schedule picks the node for a
// replica, see package scheduler. Every node has one worker that does one
// thing after the other: the first replica of a model with waiting requests
// comes first, then further replicas of busy models, then builds, then
// refilling standbys. Doing one at a time keeps each resume fast, because
// parallel resumes share the bandwidth of host memory; the workers of
// different nodes run in parallel.
type Activator struct {
	Client client.Client
	Router *router.Router
	Log    *slog.Logger
	// Metrics records activations; nil records nothing.
	Metrics *metrics.Metrics
	// Poll is the interval of status checks, 500 ms by default.
	Poll time.Duration
	// DrainTimeout is how long a replica may take to finish its requests
	// before it is ended for another model, 10 minutes by default.
	DrainTimeout time.Duration
	// ReadyTimeout is how long a replica may take to become ready, 15
	// minutes by default.
	ReadyTimeout time.Duration
	// MaxBuilds limits the builds that run at the same time in the cluster;
	// 0 means no limit.
	MaxBuilds int
	// OnDone is called after every task, so that the controller looks at the
	// model again.
	OnDone func(key types.NamespacedName)
	// Fetchable, if set, reports that the registry has the image of the
	// model for the profile of the node.
	Fetchable func(ctx context.Context, m *v1alpha1.Model, node string) bool
	// Fetching, if set, reports that the node fetches the image of the model.
	Fetching func(key types.NamespacedName, node string) bool
	// OnStarted, if set, is called after a replica of the model became
	// ready.
	OnStarted func(key types.NamespacedName)

	mu         sync.Mutex
	starting   map[string]bool // pods whose start runs, namespace/name
	nodes      map[string]*nodeQueue
	pending    map[taskKey]bool
	failures   map[taskKey]*failure
	active     map[types.NamespacedName]bool // models whose replica starts
	scheduling map[types.NamespacedName]bool
	noRoom     map[types.NamespacedName]bool
	wantBuilds map[buildKey]bool
	// forced are models that get a replica without waiting requests: for
	// minReplicas or an action of a user.
	forced map[types.NamespacedName]bool
}

// Force starts a replica of the model although no request waits for it.
func (a *Activator) Force(ctx context.Context, key types.NamespacedName, first bool) {
	a.mu.Lock()
	if a.forced == nil {
		a.forced = map[types.NamespacedName]bool{}
	}
	a.forced[key] = true
	a.mu.Unlock()
	kind := taskMore
	if first {
		kind = taskFirst
	}
	a.Schedule(ctx, key, kind)
}

func (a *Activator) isForced(key types.NamespacedName) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.forced[key]
}

func (a *Activator) unforce(key types.NamespacedName) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.forced, key)
}

// failure is the backoff of a model after failed tasks.
type failure struct {
	count int
	until time.Time
	err   string
}

const (
	backoffBase = 10 * time.Second
	backoffMax  = 5 * time.Minute
)

// apiBackoff retries writes on passing errors of the API server for about
// half a minute, long enough for etcd to catch up after a stall.
var apiBackoff = wait.Backoff{Steps: 6, Duration: 500 * time.Millisecond, Factor: 2, Jitter: 0.1}

func (a *Activator) markStarting(p *corev1.Pod, on bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.starting == nil {
		a.starting = map[string]bool{}
	}
	k := p.Namespace + "/" + p.Name
	if on {
		a.starting[k] = true
	} else {
		delete(a.starting, k)
	}
}

// Starting reports whether a start of the pod runs.
func (a *Activator) Starting(namespace, name string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.starting[namespace+"/"+name]
}

// LastError is the error of the last failed task of a model while its
// backoff lasts, or "".
func (a *Activator) LastError(key types.NamespacedName) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	for tk, f := range a.failures {
		if tk.model == key && time.Now().Before(f.until) {
			return f.err
		}
	}
	return ""
}

// backingOff reports whether tasks of this kind wait after failures. The
// kinds back off separately, so that a failed refill of standbys does not
// delay the replica that waiting requests need.
func (a *Activator) backingOff(key taskKey) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	f := a.failures[key]
	return f != nil && time.Now().Before(f.until)
}

func (a *Activator) record(key taskKey, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failures == nil {
		a.failures = map[taskKey]*failure{}
	}
	if err == nil {
		delete(a.failures, key)
		return
	}
	f := a.failures[key]
	if f == nil {
		f = &failure{}
		a.failures[key] = f
	}
	f.count++
	d := backoffBase << min(f.count-1, 10)
	f.until, f.err = time.Now().Add(min(d, backoffMax)), err.Error()
}

// taskKind orders the work of a node: lower kinds go first.
type taskKind int

const (
	taskFirst taskKind = iota
	taskMore
	taskBuild
	taskStandby
)

func (k taskKind) String() string {
	return [...]string{"first replica", "more replicas", "build", "standby"}[k]
}

type taskKey struct {
	model types.NamespacedName
	kind  taskKind
	node  string
}

func (k taskKind) activation() bool { return k == taskFirst || k == taskMore }

type nodeQueue struct {
	wake    chan struct{}
	tasks   []taskKey
	running *taskKey
}

// Enqueue asks for work on a node. Duplicate requests are merged; a start of
// a model waits on one node only.
func (a *Activator) Enqueue(ctx context.Context, node string, key types.NamespacedName, kind taskKind) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nodes == nil {
		a.nodes, a.pending = map[string]*nodeQueue{}, map[taskKey]bool{}
	}
	tk := taskKey{key, kind, node}
	if a.pending[tk] || (kind.activation() && a.pendingStart(key, kind)) {
		return
	}
	q, ok := a.nodes[node]
	if !ok {
		q = &nodeQueue{wake: make(chan struct{}, 1)}
		a.nodes[node] = q
		go a.work(ctx, node, q)
	}
	a.pending[tk] = true
	q.tasks = append(q.tasks, tk)
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

// pendingStart reports whether a start of the kind waits on any node.
// Callers hold a.mu.
func (a *Activator) pendingStart(key types.NamespacedName, kind taskKind) bool {
	for tk := range a.pending {
		if tk.model == key && tk.kind == kind {
			return true
		}
	}
	return false
}

// queued is the number of starts and builds that wait on the node's worker
// or run there.
func (a *Activator) queued(node string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	q := a.nodes[node]
	if q == nil {
		return 0
	}
	n := 0
	for _, t := range q.tasks {
		if t.kind <= taskBuild {
			n++
		}
	}
	if q.running != nil && q.running.kind <= taskBuild {
		n++
	}
	return n
}

func (a *Activator) next(q *nodeQueue) (taskKey, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	q.running = nil
	if len(q.tasks) == 0 {
		return taskKey{}, false
	}
	best := 0
	for i, t := range q.tasks {
		if t.kind < q.tasks[best].kind {
			best = i
		}
	}
	t := q.tasks[best]
	q.tasks = slices.Delete(q.tasks, best, best+1)
	delete(a.pending, t)
	q.running = &t
	return t, true
}

func (a *Activator) work(ctx context.Context, node string, q *nodeQueue) {
	for {
		t, ok := a.next(q)
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-q.wake:
				continue
			}
		}
		if a.backingOff(t) {
			if a.OnDone != nil {
				a.OnDone(t.model)
			}
			continue
		}
		var err error
		switch t.kind {
		case taskFirst, taskMore:
			err = a.activate(ctx, node, t.model, t.kind == taskFirst)
		case taskStandby:
			err = a.addStandby(ctx, node, t.model)
		case taskBuild:
			err = a.freeForBuild(ctx, node, t.model)
		}
		switch {
		case errors.Is(err, errPodDeleted):
			// Someone else ended the pod; not a reason to wait.
			a.Log.Info("task given up", "node", node, "model", t.model.String(), "task", t.kind.String(), "reason", err)
		case err != nil && !errors.Is(err, errNothingToDo) && ctx.Err() == nil:
			a.Log.Warn("task failed", "node", node, "model", t.model.String(), "task", t.kind.String(), "error", err)
			a.record(t, err)
		case err == nil:
			a.record(t, nil)
		}
		if a.OnDone != nil {
			a.OnDone(t.model)
		}
	}
}

// Schedule picks the node for a replica of the model and queues the start
// there, or marks a node for a build when no node with an image has room.
// It does nothing while a start of the model waits or runs.
func (a *Activator) Schedule(ctx context.Context, key types.NamespacedName, kind taskKind) {
	a.mu.Lock()
	if a.scheduling == nil {
		a.scheduling = map[types.NamespacedName]bool{}
	}
	if a.scheduling[key] || a.active[key] || a.pendingStart(key, taskFirst) || a.pendingStart(key, taskMore) {
		a.mu.Unlock()
		return
	}
	a.scheduling[key] = true
	a.mu.Unlock()
	go func() {
		defer func() {
			a.mu.Lock()
			delete(a.scheduling, key)
			a.mu.Unlock()
		}()
		if need, _ := a.Router.NeedsReplica(key); !need && !a.isForced(key) {
			return
		}
		choices, err := a.place(ctx, key, kind)
		if err != nil {
			if ctx.Err() == nil && !apierrors.IsNotFound(err) {
				a.Log.Warn("placing a replica failed", "model", key.String(), "error", err)
			}
			return
		}
		a.mu.Lock()
		if a.noRoom == nil {
			a.noRoom = map[types.NamespacedName]bool{}
		}
		a.noRoom[key] = len(choices) == 0
		a.mu.Unlock()
		if len(choices) == 0 {
			return
		}
		c := choices[0]
		if c.Action == scheduler.Build || c.Action == scheduler.Fetch {
			a.Log.Info("preparing the image on another node, no node with an image has room", "model", key.String(), "node", c.Node, "how", c.Action)
			a.mu.Lock()
			if a.wantBuilds == nil {
				a.wantBuilds = map[buildKey]bool{}
			}
			a.wantBuilds[buildKey{key, c.Node}] = true
			a.mu.Unlock()
			if a.OnDone != nil {
				a.OnDone(key)
			}
			return
		}
		a.Enqueue(ctx, c.Node, key, kind)
	}()
}

// NoRoom reports that the last placement of the model found no node with
// room for a replica.
func (a *Activator) NoRoom(key types.NamespacedName) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.noRoom[key]
}

// BuildWanted reports that the scheduler chose the node for a build of the
// model.
func (a *Activator) BuildWanted(key types.NamespacedName, node string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.wantBuilds[buildKey{key, node}]
}

// WantBuild asks for a build of the model on the node, as the scheduler
// does when no node with an image has room.
func (a *Activator) WantBuild(key types.NamespacedName, node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wantBuilds == nil {
		a.wantBuilds = map[buildKey]bool{}
	}
	a.wantBuilds[buildKey{key, node}] = true
}

// BuildDone forgets the build the scheduler asked for on the node.
func (a *Activator) BuildDone(key types.NamespacedName, node string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.wantBuilds, buildKey{key, node})
}

// place collects what the scheduler needs to know about the nodes of the
// model and returns its choices.
func (a *Activator) place(ctx context.Context, key types.NamespacedName, kind taskKind) ([]scheduler.Choice, error) {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return nil, err
	}
	in, _, err := a.schedulerInput(ctx, m, pods, kind)
	if err != nil {
		return nil, err
	}
	return scheduler.Place(in), nil
}

// schedulerInput collects what the scheduler needs to know about the nodes
// of the model, and the replicas of other models that would end on each.
func (a *Activator) schedulerInput(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod, kind taskKind) (scheduler.Input, map[string][]string, error) {
	key := client.ObjectKeyFromObject(m)
	nodes, err := placement(ctx, a.Client, m)
	if err != nil {
		return scheduler.Input{}, nil, err
	}
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws, client.InNamespace(m.Namespace)); err != nil {
		return scheduler.Input{}, nil, err
	}
	suspended := map[string]bool{}
	for _, w := range ws.Items {
		suspended[w.Name] = w.Status.Phase == v1alpha1.PhaseSuspended
	}
	hash := templateHash(m)
	building := map[string]bool{}
	replicas := map[string]int{}
	standby := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		if podGone(p) {
			continue
		}
		switch roleOf(p) {
		case v1alpha1.RoleBuild:
			building[p.Spec.NodeName] = p.Labels[LabelTemplateHash] == hash || building[p.Spec.NodeName]
		case v1alpha1.RoleReplica:
			replicas[p.Spec.NodeName]++
		case v1alpha1.RoleStandby:
			if ns := nodeStatus(m, p.Spec.NodeName); ns != nil && p.Labels[LabelTemplateHash] == ns.TemplateHash && suspended[p.Name] {
				standby[p.Spec.NodeName] = true
			}
		}
	}
	count := int(gpuCount(&m.Spec.Template))
	first := kind == taskFirst
	in := scheduler.Input{GPUs: count, AllowBuild: m.Spec.Placement.Images != v1alpha1.ImagesEverywhere && len(building) == 0}
	a.Router.WithStats(key, func(s *demand.Stats) {
		in.Times.Standby, in.Times.Cache, in.Times.Disk = s.Times()
		in.Times.Build, in.Times.Fetch = s.Build, s.Fetch
	})
	evict := map[string][]string{}
	for _, n := range nodes {
		sn := scheduler.Node{Name: n.Name, Unavailable: n.Unavailable}
		a.Router.WithStats(key, func(s *demand.Stats) {
			sn.Times.Standby, sn.Times.Cache, sn.Times.Disk, sn.Times.Build = s.TimesOn(n.Name)
		})
		if n.Unavailable != "" {
			in.Nodes = append(in.Nodes, sn)
			continue
		}
		img, ready := readyOn(m, n.Name)
		free, err := a.freeGPUs(ctx, n.Name)
		if err != nil {
			sn.Unavailable = err.Error()
			in.Nodes = append(in.Nodes, sn)
			continue
		}
		sn.Ready, sn.Building, sn.Standby = ready, building[n.Name] || a.isFetching(key, n.Name), standby[n.Name]
		if !ready && a.Fetchable != nil {
			sn.Fetchable = a.Fetchable(ctx, m, n.Name)
		}
		sn.Queued, sn.FreeGPUs = a.queued(n.Name), free
		sn.Replicas, sn.MaxReplicas = replicas[n.Name], int(m.Spec.Placement.MaxReplicasPerNode)
		sn.BackingOff = a.backingOff(taskKey{key, kind, n.Name})
		if ready && !sn.Standby {
			sn.Cached = a.imageCached(ctx, n.Name, m.Namespace, img)
		}
		if free < count {
			vs, err := a.victims(ctx, n.Name, key, first)
			if err == nil {
				got := free
				for _, v := range vs {
					if got >= count {
						break
					}
					got += v.gpus
					sn.FreeableGPUs += v.gpus
					sn.EvictSeconds += evictSeconds(v)
					evict[n.Name] = append(evict[n.Name], v.model.Namespace+"/"+v.pod)
				}
			}
		}
		in.Nodes = append(in.Nodes, sn)
	}
	return in, evict, nil
}

// Readiness estimates for every node of the model how its next replica
// would start there now. It is what the scheduler would see for a first
// replica.
func (a *Activator) Readiness(ctx context.Context, m *v1alpha1.Model) (map[string]v1alpha1.NodeReadiness, error) {
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.InNamespace(m.Namespace), client.MatchingLabels{LabelModel: m.Name}); err != nil {
		return nil, err
	}
	in, evict, err := a.schedulerInput(ctx, m, pods.Items, taskFirst)
	if err != nil {
		return nil, err
	}
	free := map[string]int{}
	for _, n := range in.Nodes {
		free[n.Name] = n.FreeGPUs
	}
	out := map[string]v1alpha1.NodeReadiness{}
	for _, e := range scheduler.Evaluate(in) {
		r := v1alpha1.NodeReadiness{Source: v1alpha1.ReadinessSource(e.Action), FreeGPUs: int32(free[e.Node]), Reason: e.Reason}
		if e.Seconds > 0 && (e.Startable || e.Action == scheduler.Build || e.Action == scheduler.Fetch) {
			r.Seconds = strconv.FormatFloat(e.Seconds, 'f', 1, 64)
		}
		if e.Evict {
			r.Evict = evict[e.Node]
		}
		out[e.Node] = r
	}
	return out, nil
}

// evictSeconds is the cost of ending a replica for another model: a few
// seconds for an idle one, more for one that must finish its requests.
func evictSeconds(v victim) float64 {
	if v.inflight > 0 {
		return 30
	}
	return 3
}

var (
	errNothingToDo = errors.New("nothing to do")
	// errPodDeleted means the pod of a task was deleted, by the controller
	// following the plan or by someone else.
	errPodDeleted = errors.New("the pod was deleted")
)

func (a *Activator) poll() time.Duration {
	if a.Poll > 0 {
		return a.Poll
	}
	return 500 * time.Millisecond
}

// modelPods returns the model and its pods.
func (a *Activator) modelPods(ctx context.Context, key types.NamespacedName) (*v1alpha1.Model, []corev1.Pod, error) {
	m := &v1alpha1.Model{}
	if err := a.Client.Get(ctx, key, m); err != nil {
		return nil, nil, err
	}
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabels{LabelModel: key.Name}); err != nil {
		return nil, nil, err
	}
	return m, pods.Items, nil
}

// activate starts a replica of the model on the node: from a standby if
// there is one, otherwise from the node's image. For the first replica it
// ends idle replicas of other models if their GPUs are needed.
func (a *Activator) activate(ctx context.Context, node string, key types.NamespacedName, first bool) error {
	need, none := a.Router.NeedsReplica(key)
	forced := !need && a.isForced(key)
	if forced {
		need, none = true, a.Router.ReadyReplicas(key) == 0
	}
	if !need || none != first {
		return errNothingToDo
	}
	a.mu.Lock()
	if a.active == nil {
		a.active = map[types.NamespacedName]bool{}
	}
	if a.active[key] {
		a.mu.Unlock()
		return errNothingToDo
	}
	a.active[key] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.active, key)
		a.mu.Unlock()
	}()
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return err
	}
	image, ok := readyOn(m, node)
	if !ok {
		return errNothingToDo // the build comes first; waiting requests are woken by the image
	}
	hash := nodeStatus(m, node).TemplateHash
	starting, replicas, here := 0, 0, 0
	for i := range pods {
		p := &pods[i]
		if podGone(p) || roleOf(p) != v1alpha1.RoleReplica {
			continue
		}
		replicas++
		if p.Spec.NodeName == node {
			here++
		}
		if !podReady(p) {
			starting++
		}
	}
	if starting > 0 || replicas >= int(max(m.Spec.MaxReplicas, 1)) {
		if starting == 0 {
			a.unforce(key)
		}
		return errNothingToDo
	}
	if lim := int(m.Spec.Placement.MaxReplicasPerNode); lim > 0 && here >= lim {
		return errNothingToDo
	}
	a.unforce(key)
	start := time.Now()
	if !forced {
		a.Router.WithStats(key, func(s *demand.Stats) { s.DemandEvent(start, first) })
	}

	count := gpuCount(&m.Spec.Template)
	evicted, err := a.makeRoom(ctx, node, key, int(count), first)
	if err != nil {
		return err
	}

	var standby *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) != v1alpha1.RoleStandby || podGone(p) || p.Spec.NodeName != node || p.Labels[LabelTemplateHash] != hash {
			continue
		}
		w := &v1alpha1.GPUWorkload{}
		if err := a.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err != nil || w.Status.Phase != v1alpha1.PhaseSuspended {
			continue
		}
		standby = p
		break
	}
	source := v1alpha1.SourceStandby
	var pod *corev1.Pod
	cached := false
	if standby != nil {
		pod = standby
		patch := client.MergeFrom(pod.DeepCopy())
		pod.Labels[LabelRole] = string(v1alpha1.RoleReplica)
		if err := retry.OnError(apiBackoff, transient, func() error { return a.Client.Patch(ctx, pod, patch) }); err != nil {
			return fmt.Errorf("making standby %s a replica: %w", pod.Name, err)
		}
		if err := retry.OnError(apiBackoff, transient, func() error {
			return a.setState(ctx, client.ObjectKeyFromObject(pod), v1alpha1.WorkloadRunning)
		}); err != nil {
			return err
		}
	} else {
		source = v1alpha1.SourceImage
		cached = a.imageCached(ctx, node, m.Namespace, image)
		// Ended replicas count against the node's slots until their pods
		// are gone; the kubelet would reject the new pod before.
		if err := a.waitSlots(ctx, node, int64(count)); err != nil {
			return err
		}
		pod = newPod(m, v1alpha1.RoleReplica, hash, image, node)
		if err := retry.OnError(apiBackoff, transient, func() error { return a.Client.Create(ctx, pod) }); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating a replica from the image: %w", err)
		}
	}
	a.Log.Info("starting a replica", "model", key.String(), "node", node, "pod", pod.Name, "source", source, "first", first, "evicted", evicted)
	a.markStarting(pod, true)
	defer a.markStarting(pod, false)
	if err := a.waitReady(ctx, client.ObjectKeyFromObject(pod)); err != nil {
		return fmt.Errorf("replica %s: %w", pod.Name, err)
	}
	d := time.Since(start)
	a.Log.Info("replica ready", "model", key.String(), "node", node, "pod", pod.Name, "source", source, "seconds", d.Seconds())
	a.Metrics.ObserveActivation(key.String(), string(source), d)
	a.Router.WithStats(key, func(s *demand.Stats) { s.Activated(node, source, cached, d.Seconds()) })
	if a.OnStarted != nil {
		a.OnStarted(key)
	}
	return a.recordActivation(ctx, key, v1alpha1.ModelActivation{
		Time: metav1.NewTime(start), Node: node, Source: source, Seconds: demand.FormatFloat(d.Seconds()), Evicted: evicted,
	})
}

func (a *Activator) recordActivation(ctx context.Context, key types.NamespacedName, act v1alpha1.ModelActivation) error {
	m := &v1alpha1.Model{}
	if err := a.Client.Get(ctx, key, m); err != nil {
		return client.IgnoreNotFound(err)
	}
	patch := client.MergeFrom(m.DeepCopy())
	m.Status.LastActivation = &act
	return client.IgnoreNotFound(retry.OnError(apiBackoff, transient, func() error { return a.Client.Status().Patch(ctx, m, patch) }))
}

// setState sets the desired state of a pod's GPUWorkload.
func (a *Activator) setState(ctx context.Context, key types.NamespacedName, state v1alpha1.WorkloadState) error {
	w := &v1alpha1.GPUWorkload{}
	if err := a.Client.Get(ctx, key, w); err != nil {
		return fmt.Errorf("reading the GPUWorkload of %s: %w", key.Name, err)
	}
	patch := client.MergeFrom(w.DeepCopy())
	w.Spec.State = state
	return a.Client.Patch(ctx, w, patch)
}

// waitReady waits until the pod is ready, and fails when it ends or its
// GPUWorkload fails.
func (a *Activator) waitReady(ctx context.Context, key types.NamespacedName) error {
	timeout := a.ReadyTimeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	seen := false
	for {
		p := &corev1.Pod{}
		if err := a.Client.Get(ctx, key, p); err != nil {
			// A pod just created is not in the cache yet.
			if apierrors.IsNotFound(err) && seen {
				return errPodDeleted
			}
		} else {
			seen = true
			if podReady(p) {
				return nil
			}
			if p.DeletionTimestamp != nil {
				return errPodDeleted
			}
			if podGone(p) {
				return fmt.Errorf("the pod ended: %s", p.Status.Phase)
			}
			w := &v1alpha1.GPUWorkload{}
			if err := a.Client.Get(ctx, key, w); err == nil && w.Status.Phase == v1alpha1.PhaseFailed {
				return fmt.Errorf("its workload failed: %s", w.Status.Message)
			}
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("not ready in time: %w", err)
		}
	}
}

// freeGPUs is the number of pool GPUs of the node that no workload holds.
// The leases come from the GPUWorkloads, which the node agent updates at
// once, and from the GPUNode, which it updates periodically.
func (a *Activator) freeGPUs(ctx context.Context, node string) (int, error) {
	n := &v1alpha1.GPUNode{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return 0, fmt.Errorf("reading the GPUNode %s: %w", node, err)
	}
	leased := map[string]bool{}
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws); err != nil {
		return 0, err
	}
	for _, w := range ws.Items {
		if w.Status.NodeName != node {
			continue
		}
		for _, c := range w.Status.Containers {
			for _, g := range c.LeasedGPUs {
				leased[g] = true
			}
		}
	}
	free := 0
	for _, g := range n.Status.GPUs {
		if g.State == v1alpha1.GPUStateReserved && g.LeasedTo == nil && !leased[g.UUID] {
			free++
		}
	}
	return free, nil
}

// waitLeased waits until the pod's workload holds its GPUs, so that the
// next task of the node sees them taken.
func (a *Activator) waitLeased(ctx context.Context, key types.NamespacedName, count int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		w := &v1alpha1.GPUWorkload{}
		if err := a.Client.Get(ctx, key, w); err == nil {
			held := 0
			for _, c := range w.Status.Containers {
				held += len(c.LeasedGPUs)
			}
			if held >= count || w.Status.Phase == v1alpha1.PhaseFailed {
				return nil
			}
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("%s holds no GPUs yet: %w", key.Name, err)
		}
	}
}

// victim is a running replica of another model that may give its GPUs.
type victim struct {
	model    types.NamespacedName
	pod      string
	gpus     int
	inflight int
	queued   int
	lastUsed time.Time
}

// victims are the running replicas of other models on the node that may
// end for this model, those to end first first. Only idle replicas, or for a
// first replica also busy ones of models without waiting requests, are
// victims, idle and long unused ones first.
func (a *Activator) victims(ctx context.Context, node string, key types.NamespacedName, first bool) ([]victim, error) {
	var victims []victim
	for _, u := range a.Router.AllUsage() {
		if u.Key == key {
			continue
		}
		replicas := 0
		for _, p := range u.Pods {
			if !p.Draining {
				replicas++
			}
		}
		for _, p := range u.Pods {
			if p.Node != node || !p.Ready || p.Draining {
				continue
			}
			// A model keeps its last replica while requests wait for it.
			if u.Queued > 0 && replicas <= 1 {
				continue
			}
			if !first && p.Inflight > 0 {
				continue
			}
			w := &v1alpha1.GPUWorkload{}
			if err := a.Client.Get(ctx, types.NamespacedName{Namespace: u.Key.Namespace, Name: p.Pod}, w); err != nil {
				continue
			}
			held := 0
			for _, c := range w.Status.Containers {
				held += len(c.LeasedGPUs)
			}
			if held == 0 {
				continue
			}
			victims = append(victims, victim{model: u.Key, pod: p.Pod, gpus: held, inflight: p.Inflight, queued: u.Queued, lastUsed: p.LastUsed})
		}
	}
	slices.SortFunc(victims, func(x, y victim) int {
		if (x.inflight == 0) != (y.inflight == 0) {
			if x.inflight == 0 {
				return -1
			}
			return 1
		}
		if x.inflight != y.inflight {
			return x.inflight - y.inflight
		}
		return x.lastUsed.Compare(y.lastUsed)
	})
	return victims, nil
}

// makeRoom ends replicas of other models on the node until count GPUs are
// free or will be once the ended ones are gone. It returns the ended pods.
func (a *Activator) makeRoom(ctx context.Context, node string, key types.NamespacedName, count int, first bool) ([]string, error) {
	free, err := a.freeGPUs(ctx, node)
	if err != nil {
		return nil, err
	}
	if free >= count {
		return nil, nil
	}
	victims, err := a.victims(ctx, node, key, first)
	if err != nil {
		return nil, err
	}
	var chosen []victim
	for _, v := range victims {
		if free >= count {
			break
		}
		chosen = append(chosen, v)
		free += v.gpus
	}
	if free < count {
		return nil, fmt.Errorf("%d GPUs needed on node %s, %d free or held by replicas that can end", count, node, free)
	}
	var ended []string
	for _, v := range chosen {
		if err := a.end(ctx, v.model, v.pod); err != nil {
			return ended, err
		}
		ended = append(ended, v.model.Namespace+"/"+v.pod)
		a.Metrics.ObserveEviction(v.model.String())
		a.Log.Info("ended a replica for another model", "node", node, "pod", v.model.Namespace+"/"+v.pod, "for", key.String())
	}
	return ended, nil
}

// end drains a replica and deletes its pod. Stateless replicas are not
// written anywhere; the model starts again from its standbys or image.
func (a *Activator) end(ctx context.Context, model types.NamespacedName, pod string) error {
	timeout := a.DrainTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	dctx, cancel := context.WithTimeout(ctx, timeout)
	err := a.Router.Drain(dctx, model, pod)
	cancel()
	if err != nil && ctx.Err() != nil {
		a.Router.Undrain(model, pod)
		return err
	}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: model.Namespace, Name: pod}}
	grace := int64(5)
	if err := a.Client.Delete(ctx, p, &client.DeleteOptions{GracePeriodSeconds: &grace}); err != nil && !apierrors.IsNotFound(err) {
		a.Router.Undrain(model, pod)
		return fmt.Errorf("deleting %s: %w", pod, err)
	}
	return nil
}

// imageCached reports whether most of an image is in the page cache of the
// node.
func (a *Activator) imageCached(ctx context.Context, node, namespace, image string) bool {
	n := &v1alpha1.GPUNode{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return false
	}
	for _, img := range n.Status.Images {
		if img.Namespace == namespace && img.Pod == image && img.SizeBytes > 0 {
			return float64(img.CachedBytes) >= 0.9*float64(img.SizeBytes)
		}
	}
	return false
}

// addStandby restores one more standby of the model on the node from the
// node's image, when the plan wants more than there are and none is being
// restored on the node.
func (a *Activator) addStandby(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	image, ok := readyOn(m, node)
	if !ok {
		return errNothingToDo
	}
	have := 0
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleStandby && !podGone(&pods[i]) && pods[i].Spec.NodeName == node {
			have++
		}
	}
	if have >= int(wantStandby(m, node)) {
		return errNothingToDo
	}
	if busy, err := a.restoring(ctx, node); err != nil || busy {
		return errNothingToDo
	}
	if ok, err := a.slotsFree(ctx, node, int64(gpuCount(&m.Spec.Template))); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("no free %s slot on node %s for a standby", ResourceName, node)
		}
		return err
	}
	pod := newPod(m, v1alpha1.RoleStandby, nodeStatus(m, node).TemplateHash, image, node)
	if err := a.Client.Create(ctx, pod); err != nil {
		return fmt.Errorf("creating a standby: %w", err)
	}
	a.Log.Info("restoring a standby", "model", key.String(), "node", node, "pod", pod.Name)
	// The worker does not wait for the restore: restoring() keeps the next
	// standby of the node back until this one is suspended.
	return nil
}

// restoring reports whether a workload on the node is being read from disk.
func (a *Activator) restoring(ctx context.Context, node string) (bool, error) {
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws); err != nil {
		return false, err
	}
	phases := map[types.NamespacedName]v1alpha1.WorkloadPhase{}
	for _, w := range ws.Items {
		if w.Status.NodeName == node && w.Status.Phase == v1alpha1.PhaseRestoring {
			return true, nil
		}
		phases[client.ObjectKeyFromObject(&w)] = w.Status.Phase
	}
	// A standby just created may not have its GPUWorkload yet.
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.MatchingFields{"spec.nodeName": node}, client.MatchingLabels{LabelRole: string(v1alpha1.RoleStandby)}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if podGone(p) {
			continue
		}
		switch phases[client.ObjectKeyFromObject(p)] {
		case v1alpha1.PhaseSuspended, v1alpha1.PhaseFailed:
		default:
			return true, nil
		}
	}
	return false, nil
}

// waitSlots waits until the node can admit a pod requesting n of
// Kybernate's GPU resource.
func (a *Activator) waitSlots(ctx context.Context, node string, n int64) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		ok, err := a.slotsFree(ctx, node, n)
		if err == nil && ok {
			return nil
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("no free %s slots on node %s for a new pod: %w", ResourceName, node, err)
		}
	}
}

// slotsFree reports whether the node can admit a pod requesting n of
// Kybernate's GPU resource.
func (a *Activator) slotsFree(ctx context.Context, node string, n int64) (bool, error) {
	nd := &corev1.Node{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, nd); err != nil {
		return false, err
	}
	q, ok := nd.Status.Allocatable[ResourceName]
	if !ok {
		return false, nil
	}
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return false, err
	}
	// The kubelet counts a pod until it has ended, also while it is being
	// deleted.
	used := int64(0)
	for i := range pods.Items {
		if ph := pods.Items[i].Status.Phase; ph != corev1.PodFailed && ph != corev1.PodSucceeded {
			used += podRequests(&pods.Items[i])
		}
	}
	return q.Value()-used >= n, nil
}

// freeForBuild makes room for the build pod of the model on the node and
// creates it, unless MaxBuilds builds run already.
func (a *Activator) freeForBuild(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	hash := templateHash(m)
	if ns := nodeStatus(m, node); ns != nil && ns.Image != "" && ns.TemplateHash == hash {
		return errNothingToDo
	}
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleBuild && pods[i].Spec.NodeName == node && pods[i].Labels[LabelTemplateHash] == hash && !podGone(&pods[i]) {
			return errNothingToDo
		}
	}
	if a.MaxBuilds > 0 {
		builds := &corev1.PodList{}
		if err := a.Client.List(ctx, builds, client.MatchingLabels{LabelRole: string(v1alpha1.RoleBuild)}); err != nil {
			return err
		}
		running := 0
		for i := range builds.Items {
			if !podGone(&builds.Items[i]) {
				running++
			}
		}
		if running >= a.MaxBuilds {
			// The controller asks again.
			return errNothingToDo
		}
	}
	if _, err := a.makeRoom(ctx, node, key, int(gpuCount(&m.Spec.Template)), true); err != nil {
		return err
	}
	if err := a.waitSlots(ctx, node, int64(gpuCount(&m.Spec.Template))); err != nil {
		return err
	}
	pod := newPod(m, v1alpha1.RoleBuild, hash, "", node)
	if err := a.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the build pod: %w", err)
	}
	a.Log.Info("building the image", "model", key.String(), "node", node, "pod", pod.Name)
	return a.waitLeased(ctx, client.ObjectKeyFromObject(pod), int(gpuCount(&m.Spec.Template)))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Activator) isFetching(key types.NamespacedName, node string) bool {
	return a.Fetching != nil && a.Fetching(key, node)
}
