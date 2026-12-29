package gateway

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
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
	rechecks   map[types.NamespacedName]bool // models OnDone is due for, see doneSoon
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
			a.doneSoon(t.model)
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
		if errors.Is(err, errNothingToDo) {
			a.doneSoon(t.model)
		} else if a.OnDone != nil {
			a.OnDone(t.model)
		}
	}
}

// recheckDelay is how long the controller waits before it looks again at a
// model whose task had nothing to do yet.
const recheckDelay = 2 * time.Second

// doneSoon calls OnDone after a while. The controller asks for the same
// task again as long as it is wanted, so calling at once would make the two
// spin until the pods change.
func (a *Activator) doneSoon(key types.NamespacedName) {
	if a.OnDone == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rechecks == nil {
		a.rechecks = map[types.NamespacedName]bool{}
	}
	if a.rechecks[key] {
		return
	}
	a.rechecks[key] = true
	time.AfterFunc(recheckDelay, func() {
		a.mu.Lock()
		delete(a.rechecks, key)
		a.mu.Unlock()
		a.OnDone(key)
	})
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
			known := a.BuildWanted(key, c.Node)
			a.WantBuild(key, c.Node)
			// The controller asks again until the image is there.
			if !known && a.OnDone != nil {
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

var (
	errNothingToDo = errors.New("nothing to do")
	// errPodDeleted means the pod of a task was deleted, by the controller
	// following the plan or by someone else.
	errPodDeleted = errors.New("the pod was deleted")
)
