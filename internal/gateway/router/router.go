package router

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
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
	names        []name
	conflicts    []name
	perReplica   int
	maxReplicas  int
	maxQueue     int
	queueTimeout time.Duration
	idleAfter    time.Duration
	hasImage     bool
	keys         [][sha256.Size]byte

	endpoints map[string]*endpoint
	queued    int
	// changed is closed and replaced whenever an endpoint becomes ready,
	// so that waiting requests look again.
	changed chan struct{}
	stats   *demand.Stats
}

// name is a name clients may request. Qualified names, <namespace>/<name>,
// belong to the models of their namespace alone and win over names without a
// namespace, which may contain a slash too, for example Qwen/Qwen3-8B.
type name struct {
	text      string
	qualified bool
}

// binding is the model a requested name leads to, and the name the model's
// server knows it by.
type binding struct {
	key    types.NamespacedName
	served string
}

// Router keeps the replicas of all models and queues requests for models
// without a ready replica. It asks the Activator for replicas.
//
// Every model is reachable as <namespace>/<name> for each of its served
// names. The names alone are reachable too, for models in the namespaces
// ShortNames allows.
type Router struct {
	mu     sync.Mutex
	routes map[types.NamespacedName]*route
	names  map[name]binding
	// ShortNames tells whether models of a namespace may serve their names
	// without the namespace. Nil allows every namespace.
	ShortNames func(namespace string) bool
	// RequireKeys refuses requests for models without API keys.
	RequireKeys bool
	// Demand is called without the lock when a model needs a replica: first
	// is true when it has none, false when its replicas are busy.
	Demand func(key types.NamespacedName, first bool)
	now    func() time.Time
}

// New returns an empty router.
func New() *Router {
	return &Router{routes: map[types.NamespacedName]*route{}, names: map[name]binding{}, now: time.Now}
}

// ModelConfig is what the router needs to know about a model.
type ModelConfig struct {
	Key types.NamespacedName
	// Created orders models that serve the same name: the older one keeps
	// it.
	Created time.Time
	// Names are the served names of the model, without its namespace.
	Names []string
	// KeyHashes are the SHA-256 hashes of the API keys of the model, hex
	// encoded. Without any, the model takes requests without a key, unless
	// the router requires keys.
	KeyHashes    []string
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
	gotImage := c.HasImage && !rt.hasImage
	rt.perReplica, rt.maxReplicas, rt.maxQueue = max(c.PerReplica, 1), max(c.MaxReplicas, 1), c.MaxQueue
	rt.queueTimeout, rt.idleAfter, rt.hasImage = c.QueueTimeout, c.IdleAfter, c.HasImage
	r.setAccess(rt, c.Created, c.Names, c.KeyHashes)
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

// SetAccess updates the names and API keys of a known model, before
// anything else of it is looked at, so that a removed key stops working even
// if the model cannot be reconciled any further.
func (r *Router) SetAccess(key types.NamespacedName, created time.Time, names, keyHashes []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.routes[key]; ok {
		r.setAccess(rt, created, names, keyHashes)
	}
}

// setAccess binds the names of a model and replaces its keys. Callers hold
// r.mu.
func (r *Router) setAccess(rt *route, created time.Time, served, keyHashes []string) {
	for _, n := range rt.names {
		if r.names[n].key == rt.key {
			delete(r.names, n)
		}
	}
	rt.created, rt.names, rt.conflicts = created, nil, nil
	rt.keys = nil
	for _, h := range keyHashes {
		// A hash that cannot be read matches no key, but the model still has
		// keys.
		var sum [sha256.Size]byte
		if b, err := hex.DecodeString(h); err == nil && len(b) == sha256.Size {
			copy(sum[:], b)
		}
		rt.keys = append(rt.keys, sum)
	}
	short := r.ShortNames == nil || r.ShortNames(rt.key.Namespace)
	for _, s := range served {
		names := []name{{rt.key.Namespace + "/" + s, true}}
		if short {
			names = append(names, name{s, false})
		}
		for _, n := range names {
			if owner, ok := r.names[n]; ok && owner.key != rt.key {
				if o := r.routes[owner.key]; o != nil && !created.Before(o.created) {
					rt.conflicts = append(rt.conflicts, n)
					continue
				}
				// This model is older and takes the name over.
				if o := r.routes[owner.key]; o != nil {
					o.names = slices.DeleteFunc(o.names, func(x name) bool { return x == n })
					o.conflicts = append(o.conflicts, n)
				}
			}
			r.names[n] = binding{key: rt.key, served: s}
			rt.names = append(rt.names, n)
		}
	}
}

// foreign reports whether a name without a namespace reads like a name of
// another namespace that has models. It is not served: otherwise a model
// could take the requests for a model there, for example while that one is
// being replaced. Callers hold r.mu.
func (r *Router) foreign(n name, owner types.NamespacedName) bool {
	ns, _, ok := strings.Cut(n.text, "/")
	if !ok || n.qualified || ns == owner.Namespace {
		return false
	}
	for k := range r.routes {
		if k.Namespace == ns {
			return true
		}
	}
	return false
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
		if r.names[n].key == key {
			delete(r.names, n)
		}
	}
	delete(r.routes, key)
	close(rt.changed)
}

// Conflicts lists the names of a model that another model serves, or that
// belong to another namespace.
func (r *Router) Conflicts(key types.NamespacedName) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rt, ok := r.routes[key]; ok {
		var out []string
		for _, n := range rt.conflicts {
			out = append(out, n.text)
		}
		for _, n := range rt.names {
			if r.foreign(n, key) {
				out = append(out, n.text)
			}
		}
		return out
	}
	return nil
}

// Lookup returns the model that serves a name, and the name its server knows
// it by: the requested name without the namespace.
func (r *Router) Lookup(requested string) (key types.NamespacedName, served string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b, ok := r.names[name{requested, true}]; ok {
		return b.key, b.served, true
	}
	n := name{requested, false}
	b, ok := r.names[n]
	if !ok || r.foreign(n, b.key) {
		return types.NamespacedName{}, "", false
	}
	return b.key, b.served, true
}

// MayRequest tells whether the bearer token could be good for any model: it
// is a key of one, or there are models that need none. The gateway asks
// before it reads the body, which names the model.
func (r *Router) MayRequest(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.routes) == 0 {
		return !r.RequireKeys
	}
	sum := sha256.Sum256([]byte(token))
	for _, rt := range r.routes {
		if r.authorized(rt, token, sum) {
			return true
		}
	}
	return false
}

// Authorize tells whether a request with the bearer token may use the
// model: the token is one of its API keys, or the model has none and the
// router does not require keys.
func (r *Router) Authorize(key types.NamespacedName, token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	rt, ok := r.routes[key]
	if !ok {
		return false
	}
	return r.authorized(rt, token, sha256.Sum256([]byte(token)))
}

// authorized checks a token and its hash against the keys of a model.
// Callers hold r.mu.
func (r *Router) authorized(rt *route, token string, sum [sha256.Size]byte) bool {
	if len(rt.keys) == 0 {
		return !r.RequireKeys
	}
	match := 0
	for _, k := range rt.keys {
		match |= subtle.ConstantTimeCompare(sum[:], k[:])
	}
	return token != "" && match == 1
}

// Names lists all served names.
func (r *Router) Names() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.names))
	for n, b := range r.names {
		if !r.foreign(n, b.key) {
			out = append(out, n.text)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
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
	// The channel of a model that was removed is closed already.
	if e.inflight == 0 && !e.ready && r.routes[rt.key] == rt {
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
