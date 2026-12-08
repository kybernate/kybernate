package router

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/internal/gateway/demand"
)

// Errors of Acquire, which the proxy turns into HTTP status codes.
var (
	// ErrUnknownModel means no Model serves the requested name.
	ErrUnknownModel = errors.New("unknown model")
	// ErrQueueFull means MaxQueue requests already wait for the model.
	ErrQueueFull = errors.New("too many requests wait for the model")
	// ErrQueueTimeout means no replica became ready within QueueTimeout.
	ErrQueueTimeout = errors.New("no replica of the model became ready in time")
)

// endpoint is one pod of a model that can serve requests.
type endpoint struct {
	pod      string
	node     string
	addr     string // host:port
	ready    bool
	draining bool
	inflight int
	lastUsed time.Time
}

// route is the routing state of one model.
type route struct {
	key          types.NamespacedName
	created      time.Time
	names        []string
	conflicts    []string
	perReplica   int
	maxReplicas  int
	maxQueue     int
	queueTimeout time.Duration
	idleAfter    time.Duration
	hasImage     bool

	endpoints map[string]*endpoint
	queued    int
	// changed is closed and replaced whenever an endpoint becomes ready,
	// so that waiting requests look again.
	changed chan struct{}
	stats   *demand.Stats
}

// Router keeps the replicas of all models and queues requests for models
// without a ready replica. It asks the Activator for replicas.
type Router struct {
	mu     sync.Mutex
	routes map[types.NamespacedName]*route
	names  map[string]types.NamespacedName
	// Demand is called without the lock when a model needs a replica: first
	// is true when it has none, false when its replicas are busy.
	Demand func(key types.NamespacedName, first bool)
	now    func() time.Time
}

// New returns an empty router.
func New() *Router {
	return &Router{routes: map[types.NamespacedName]*route{}, names: map[string]types.NamespacedName{}, now: time.Now}
}

// ModelConfig is what the router needs to know about a model.
type ModelConfig struct {
	Key types.NamespacedName
	// Created orders models that serve the same name: the older one keeps
	// it.
	Created      time.Time
	Names        []string
	PerReplica   int
	MaxReplicas  int
	MaxQueue     int
	QueueTimeout time.Duration
	IdleAfter    time.Duration
	HasImage     bool
}

// Endpoint is a pod of a model as the controller sees it.
type Endpoint struct {
	Pod   string
	Node  string
	Addr  string
	Ready bool
}

// SetModel adds or updates a model and its pods. Endpoints keep their
// counters and their draining mark. It reports whether the model is new.
func (r *Router) SetModel(c ModelConfig, eps []Endpoint) (created bool) {
	r.mu.Lock()
	rt, ok := r.routes[c.Key]
	if !ok {
		created = true
		rt = &route{key: c.Key, endpoints: map[string]*endpoint{}, changed: make(chan struct{}), stats: demand.NewStats(r.now())}
		r.routes[c.Key] = rt
	}
	for _, n := range rt.names {
		if r.names[n] == c.Key {
			delete(r.names, n)
		}
	}
	gotImage := c.HasImage && !rt.hasImage
	rt.created, rt.names, rt.conflicts = c.Created, nil, nil
	rt.perReplica, rt.maxReplicas, rt.maxQueue = max(c.PerReplica, 1), max(c.MaxReplicas, 1), c.MaxQueue
	rt.queueTimeout, rt.idleAfter, rt.hasImage = c.QueueTimeout, c.IdleAfter, c.HasImage
	for _, n := range c.Names {
		if owner, ok := r.names[n]; ok && owner != c.Key {
			if o := r.routes[owner]; o != nil && !c.Created.Before(o.created) {
				rt.conflicts = append(rt.conflicts, n)
				continue
			}
			// This model is older and takes the name over.
			if o := r.routes[owner]; o != nil {
				o.names = slices.DeleteFunc(o.names, func(x string) bool { return x == n })
				o.conflicts = append(o.conflicts, n)
			}
		}
		r.names[n] = c.Key
		rt.names = append(rt.names, n)
	}
	seen := map[string]bool{}
	becameReady := false
	for _, e := range eps {
		seen[e.Pod] = true
		cur, ok := rt.endpoints[e.Pod]
		if !ok {
			cur = &endpoint{pod: e.Pod, lastUsed: r.now()}
			rt.endpoints[e.Pod] = cur
		}
		if e.Ready && !cur.ready {
			becameReady = true
			cur.lastUsed = r.now()
		}
		cur.addr, cur.ready, cur.node = e.Addr, e.Ready, e.Node
	}
	for p, e := range rt.endpoints {
		if !seen[p] && e.inflight == 0 {
			delete(rt.endpoints, p)
		} else if !seen[p] {
			e.ready = false
		}
	}
	if becameReady || gotImage {
		close(rt.changed)
		rt.changed = make(chan struct{})
	}
	r.mu.Unlock()
	return created
}

// RemoveModel forgets a deleted model. Waiting requests fail.
func (r *Router) RemoveModel(key types.NamespacedName) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.routes[key]
	if !ok {
		return
	}
	for _, n := range rt.names {
		if r.names[n] == key {
			delete(r.names, n)
		}
	}
	delete(r.routes, key)
	close(rt.changed)
}

// Conflicts lists the names of a model that an older model serves.
func (r *Router) Conflicts(key types.NamespacedName) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.routes[key]; ok {
		return slices.Clone(rt.conflicts)
	}
	return nil
}

// Lookup returns the model that serves a name.
func (r *Router) Lookup(name string) (types.NamespacedName, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.names[name]
	return k, ok
}

// Names lists all served names.
func (r *Router) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.names))
	for n := range r.names {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}

// Ticket is an acquired replica. Done must be called when the response is
// complete.
type Ticket struct {
	Addr   string
	Pod    string
	Queued time.Duration
	// Cold reports that the request waited for a replica to start.
	Cold bool
	done func()
}

// Done releases the replica.
func (t *Ticket) Done() { t.done() }

// Acquire returns a replica for the model, waiting for one to start if
// none is ready.
func (r *Router) Acquire(ctx context.Context, key types.NamespacedName) (*Ticket, error) {
	start := r.now()
	r.mu.Lock()
	rt, ok := r.routes[key]
	if !ok {
		r.mu.Unlock()
		return nil, ErrUnknownModel
	}
	rt.stats.Request(start)
	var timeout <-chan time.Time
	queued, cold := false, false
	defer func() {
		if queued {
			r.mu.Lock()
			if cur, ok := r.routes[key]; ok && cur == rt {
				rt.queued--
			}
			r.mu.Unlock()
		}
	}()
	for {
		if e := rt.pick(); e != nil {
			e.inflight++
			e.lastUsed = r.now()
			more := rt.busy()
			r.mu.Unlock()
			if more && r.Demand != nil {
				r.Demand(key, false)
			}
			t := &Ticket{Addr: e.addr, Pod: e.pod, Queued: r.now().Sub(start), Cold: cold}
			var once sync.Once
			t.done = func() { once.Do(func() { r.release(rt, e) }) }
			return t, nil
		}
		if !queued {
			if rt.maxQueue > 0 && rt.queued >= rt.maxQueue {
				r.mu.Unlock()
				return nil, ErrQueueFull
			}
			rt.queued++
			queued, cold = true, true
			if rt.queueTimeout > 0 {
				tm := time.NewTimer(rt.queueTimeout)
				defer tm.Stop()
				timeout = tm.C
			}
		}
		changed := rt.changed
		r.mu.Unlock()
		if r.Demand != nil {
			r.Demand(key, true)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timeout:
			return nil, ErrQueueTimeout
		case <-changed:
		}
		r.mu.Lock()
		if cur, ok := r.routes[key]; !ok || cur != rt {
			r.mu.Unlock()
			queued = false
			return nil, ErrUnknownModel
		}
	}
}

func (r *Router) release(rt *route, e *endpoint) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.inflight--
	e.lastUsed = r.now()
	if e.inflight == 0 && !e.ready {
		if cur, ok := rt.endpoints[e.pod]; ok && cur == e && e.draining {
			close(rt.changed)
			rt.changed = make(chan struct{})
		}
	}
}

// pick is the ready replica with the fewest requests in flight.
func (rt *route) pick() *endpoint {
	var best *endpoint
	for _, e := range rt.endpoints {
		if !e.ready || e.draining || e.addr == "" {
			continue
		}
		if best == nil || e.inflight < best.inflight {
			best = e
		}
	}
	return best
}

// busy reports that every ready replica has its share of requests and
// another one may start.
func (rt *route) busy() bool {
	n := 0
	for _, e := range rt.endpoints {
		if e.draining {
			continue
		}
		if e.ready && e.inflight < rt.perReplica {
			return false
		}
		n++
	}
	return n < rt.maxReplicas
}

// Drain stops sending requests to a pod and waits until its requests are
// done or the context ends.
func (r *Router) Drain(ctx context.Context, key types.NamespacedName, pod string) error {
	for {
		r.mu.Lock()
		rt, ok := r.routes[key]
		var e *endpoint
		if ok {
			e = rt.endpoints[pod]
		}
		if e == nil {
			r.mu.Unlock()
			return nil
		}
		e.draining = true
		if e.inflight == 0 {
			r.mu.Unlock()
			return nil
		}
		changed := rt.changed
		r.mu.Unlock()
		t := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-changed:
		case <-t.C:
		}
		t.Stop()
	}
}

// Undrain lets a pod serve again, after a drain that was given up.
func (r *Router) Undrain(key types.NamespacedName, pod string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.routes[key]; ok {
		if e := rt.endpoints[pod]; e != nil {
			e.draining = false
		}
	}
}

// Usage is the routing view of one pod.
type Usage struct {
	Pod      string
	Node     string
	Ready    bool
	Draining bool
	Inflight int
	LastUsed time.Time
}

// ModelUsage is the routing view of a model.
type ModelUsage struct {
	Key    types.NamespacedName
	Queued int
	Pods   []Usage
}

// Usage returns the routing view of a model.
func (r *Router) Usage(key types.NamespacedName) (ModelUsage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.routes[key]
	if !ok {
		return ModelUsage{}, false
	}
	return rt.usage(), true
}

// AllUsage returns the routing view of every model.
func (r *Router) AllUsage() []ModelUsage {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]ModelUsage, 0, len(r.routes))
	for _, rt := range r.routes {
		out = append(out, rt.usage())
	}
	return out
}

func (rt *route) usage() ModelUsage {
	u := ModelUsage{Key: rt.key, Queued: rt.queued}
	for _, e := range rt.endpoints {
		u.Pods = append(u.Pods, Usage{Pod: e.pod, Node: e.node, Ready: e.ready, Draining: e.draining, Inflight: e.inflight, LastUsed: e.lastUsed})
	}
	slices.SortFunc(u.Pods, func(a, b Usage) int {
		if a.Pod < b.Pod {
			return -1
		}
		if a.Pod > b.Pod {
			return 1
		}
		return 0
	})
	return u
}

// ReadyReplicas is the number of ready replicas of the model that are not
// draining.
func (r *Router) ReadyReplicas(key types.NamespacedName) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.routes[key]
	if !ok {
		return 0
	}
	n := 0
	for _, e := range rt.endpoints {
		if e.ready && !e.draining {
			n++
		}
	}
	return n
}

// NeedsReplica reports whether requests wait for the model or its replicas
// are busy, and whether it has no ready replica at all.
func (r *Router) NeedsReplica(key types.NamespacedName) (need, first bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.routes[key]
	if !ok {
		return false, false
	}
	if rt.pick() == nil {
		return rt.queued > 0, true
	}
	return rt.busy() && rt.inflightTotal() > 0, false
}

func (rt *route) inflightTotal() int {
	n := 0
	for _, e := range rt.endpoints {
		n += e.inflight
	}
	return n
}

// WithStats runs f with the statistics of a model under the lock.
func (r *Router) WithStats(key types.NamespacedName, f func(*demand.Stats)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.routes[key]; ok {
		f(rt.stats)
	}
}
