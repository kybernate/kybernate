package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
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
)

// Activator starts replicas on demand. Every node has one worker that does
// one thing after the other: the first replica of a model with waiting
// requests comes first, then further replicas of busy models, then builds,
// then refilling standbys. Doing one at a time keeps each resume fast,
// because parallel resumes share the bandwidth of host memory.
type Activator struct {
	Client client.Client
	Router *Router
	Log    *slog.Logger
	// Metrics records activations; nil records nothing.
	Metrics *Metrics
	// Poll is the interval of status checks, 500 ms by default.
	Poll time.Duration
	// DrainTimeout is how long a replica may take to finish its requests
	// before it is ended for another model, 10 minutes by default.
	DrainTimeout time.Duration
	// ReadyTimeout is how long a replica may take to become ready, 15
	// minutes by default.
	ReadyTimeout time.Duration
	// OnDone is called after every task, so that the controller looks at the
	// model again.
	OnDone func(key types.NamespacedName)

	mu       sync.Mutex
	starting map[string]bool // pods whose start runs, namespace/name
	nodes    map[string]*nodeQueue
	pending  map[taskKey]bool
	failures map[taskKey]*failure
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
}

type nodeQueue struct {
	wake  chan struct{}
	tasks []taskKey
}

// Enqueue asks for work on the model's node. Duplicate requests are merged.
func (a *Activator) Enqueue(ctx context.Context, node string, key types.NamespacedName, kind taskKind) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.nodes == nil {
		a.nodes, a.pending = map[string]*nodeQueue{}, map[taskKey]bool{}
	}
	tk := taskKey{key, kind}
	if a.pending[tk] {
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

func (a *Activator) next(q *nodeQueue) (taskKey, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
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

// activate starts a replica of the model: from a standby if there is one,
// otherwise from the image. For the first replica it ends idle replicas of
// other models if their GPUs are needed.
func (a *Activator) activate(ctx context.Context, node string, key types.NamespacedName, first bool) error {
	need, none := a.Router.NeedsReplica(key)
	if !need || none != first {
		return errNothingToDo
	}
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return err
	}
	if m.Status.Image == "" || m.Status.Phase != v1alpha1.ModelReady {
		return errNothingToDo // the build comes first; waiting requests are woken by the image
	}
	starting := 0
	replicas := 0
	for i := range pods {
		p := &pods[i]
		if podGone(p) || roleOf(p) != v1alpha1.RoleReplica {
			continue
		}
		replicas++
		if !podReady(p) {
			starting++
		}
	}
	if starting > 0 || replicas >= int(max(m.Spec.MaxReplicas, 1)) {
		return errNothingToDo
	}
	start := time.Now()
	a.Router.withStats(key, func(s *stats) { s.demandEvent(start, first) })

	count := gpuCount(&m.Spec.Template)
	evicted, err := a.makeRoom(ctx, node, key, int(count), first)
	if err != nil {
		return err
	}

	var standby *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) != v1alpha1.RoleStandby || podGone(p) || p.Labels[LabelTemplateHash] != m.Status.TemplateHash {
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
		cached = a.imageCached(ctx, node, m)
		// Ended replicas count against the node's slots until their pods
		// are gone; the kubelet would reject the new pod before.
		if err := a.waitSlots(ctx, node, int64(count)); err != nil {
			return err
		}
		pod = newPod(m, v1alpha1.RoleReplica, m.Status.TemplateHash, m.Status.Image)
		if err := retry.OnError(apiBackoff, transient, func() error { return a.Client.Create(ctx, pod) }); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating a replica from the image: %w", err)
		}
	}
	a.Log.Info("starting a replica", "model", key.String(), "pod", pod.Name, "source", source, "first", first, "evicted", evicted)
	a.markStarting(pod, true)
	defer a.markStarting(pod, false)
	if err := a.waitReady(ctx, client.ObjectKeyFromObject(pod)); err != nil {
		return fmt.Errorf("replica %s: %w", pod.Name, err)
	}
	d := time.Since(start)
	a.Log.Info("replica ready", "model", key.String(), "pod", pod.Name, "source", source, "seconds", d.Seconds())
	a.Metrics.observeActivation(key.String(), string(source), d)
	a.Router.withStats(key, func(s *stats) { s.activated(source, cached, d.Seconds()) })
	return a.recordActivation(ctx, key, v1alpha1.ModelActivation{
		Time: metav1.NewTime(start), Source: source, Seconds: formatFloat(d.Seconds()), Evicted: evicted,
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

// makeRoom ends replicas of other models until count GPUs are free or will
// be once the ended ones are gone. Only idle replicas, or for a first
// replica also busy ones of models without waiting requests, are ended,
// idle and long unused ones first. It returns the ended pods.
func (a *Activator) makeRoom(ctx context.Context, node string, key types.NamespacedName, count int, first bool) ([]string, error) {
	free, err := a.freeGPUs(ctx, node)
	if err != nil {
		return nil, err
	}
	if free >= count {
		return nil, nil
	}
	var victims []victim
	for _, u := range a.Router.AllUsage() {
		if u.Key == key || u.Node != node {
			continue
		}
		replicas := 0
		for _, p := range u.Pods {
			if !p.Draining {
				replicas++
			}
		}
		for _, p := range u.Pods {
			if !p.Ready || p.Draining {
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
	var chosen []victim
	for _, v := range victims {
		if free >= count {
			break
		}
		chosen = append(chosen, v)
		free += v.gpus
	}
	if free < count {
		return nil, fmt.Errorf("%d GPUs needed, %d free or held by replicas that can end", count, free)
	}
	var ended []string
	for _, v := range chosen {
		if err := a.end(ctx, v.model, v.pod); err != nil {
			return ended, err
		}
		ended = append(ended, v.model.Namespace+"/"+v.pod)
		a.Metrics.observeEviction(v.model.String())
		a.Log.Info("ended a replica for another model", "pod", v.model.Namespace+"/"+v.pod, "for", key.String())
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

// imageCached reports whether most of the model's image is in the page
// cache of the node.
func (a *Activator) imageCached(ctx context.Context, node string, m *v1alpha1.Model) bool {
	n := &v1alpha1.GPUNode{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return false
	}
	for _, img := range n.Status.Images {
		if img.Namespace == m.Namespace && img.Pod == m.Status.Image && img.SizeBytes > 0 {
			return float64(img.CachedBytes) >= 0.9*float64(img.SizeBytes)
		}
	}
	return false
}

// addStandby restores one more standby of the model from its image, when
// the plan wants more than there are and none is being restored on the node.
func (a *Activator) addStandby(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	if m.Status.Phase != v1alpha1.ModelReady || m.Status.Image == "" {
		return errNothingToDo
	}
	have := 0
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleStandby && !podGone(&pods[i]) {
			have++
		}
	}
	if have >= int(wantStandby(m)) {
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
	pod := newPod(m, v1alpha1.RoleStandby, m.Status.TemplateHash, m.Status.Image)
	if err := a.Client.Create(ctx, pod); err != nil {
		return fmt.Errorf("creating a standby: %w", err)
	}
	a.Log.Info("restoring a standby", "model", key.String(), "pod", pod.Name)
	// The worker does not wait for the restore: restoring() keeps the next
	// standby of the node back until this one is suspended.
	return nil
}

// wantStandby is the number of standbys the model should have.
func wantStandby(m *v1alpha1.Model) int32 {
	// maxStandby defaults to 2 in the CRD; an explicit 0 keeps none beyond
	// minStandby.
	n := max(m.Status.Plan.Standby, m.Spec.MinStandby)
	return min(n, max(m.Spec.MaxStandby, m.Spec.MinStandby))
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

// freeForBuild makes room for the build pod of the model and creates it.
func (a *Activator) freeForBuild(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	hash := templateHash(m)
	if m.Status.TemplateHash == hash && m.Status.Image != "" {
		return errNothingToDo
	}
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleBuild && pods[i].Labels[LabelTemplateHash] == hash && !podGone(&pods[i]) {
			return errNothingToDo
		}
	}
	if _, err := a.makeRoom(ctx, node, key, int(gpuCount(&m.Spec.Template)), true); err != nil {
		return err
	}
	if err := a.waitSlots(ctx, node, int64(gpuCount(&m.Spec.Template))); err != nil {
		return err
	}
	pod := newPod(m, v1alpha1.RoleBuild, hash, "")
	if err := a.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the build pod: %w", err)
	}
	a.Log.Info("building the image", "model", key.String(), "pod", pod.Name)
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
