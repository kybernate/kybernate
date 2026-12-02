// Package planner decides how many standbys of each model a node keeps in
// host memory and which model images it keeps in the page cache. A model on
// several nodes is planned on each of them with its share, see Model.Nodes.
//
// A standby resumes onto GPUs in seconds. Without one, a replica is restored
// from the image, faster when the image files are in the page cache than
// from disk. Each standby and each cached image costs host memory, and the
// node's budget is limited. The planner gives the memory to what saves the
// most waiting time per byte:
//
//	V(m, k) = α_m · P(D_m ≥ k) · w_m(k) · (t_fallback,m − t_standby,m) · priority_m
//
// is the value of the k-th standby of model m: α is the expected number of
// demand events per hour, P(D ≥ k) the share of them that need at least k
// replicas within their first minute, w(k) the requests the k-th replica
// serves in that minute, and the difference of the times is what a standby
// saves against restoring from the image. A cached image saves the
// difference between disk and page cache for every replica that finds no
// standby. Units are taken greedily by value per byte; because the value
// falls with k, a model in frequent and large demand gets several standbys
// and a rarely used one at most its image in the page cache.
//
// Hysteresis keeps the plan calm: at most one change per Interval, and an
// existing unit gives way to a new one only if the new one is worth at least
// Replace times as much per byte and the existing one is older than MinAge.
package planner

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
)

// Model is what the planner knows about one model on the node.
type Model struct {
	// Name identifies the model, for example namespace/name.
	Name string
	// Priority weighs the model's value; 0 means only MinStandby.
	Priority float64
	// MinStandby and MaxStandby bound the standbys.
	MinStandby, MaxStandby int
	// DemandRate is the expected number of demand events per hour.
	DemandRate float64
	// RampUp counts past activations by the replicas they needed in their
	// first minute: index 0 one replica, index 1 two, ...
	RampUp []int
	// RampRequests is the mean number of requests in the first minute after
	// an activation.
	RampRequests float64
	// StandbySeconds, CachedSeconds and DiskSeconds are the times to a ready
	// replica from a standby, the cached image and the image on disk.
	StandbySeconds, CachedSeconds, DiskSeconds float64
	// StandbyBytes and ImageBytes are the host memory of one standby and of
	// the cached image.
	StandbyBytes, ImageBytes int64
	// HasImage reports that the model has an image; without one nothing can
	// be planned.
	HasImage bool
	// Nodes is the number of nodes with an image of the model, and Rank the
	// place of this node among them, from 0. The standbys of a model count
	// on all its nodes: the k-th standby of this node is the
	// ((k-1)·Nodes+Rank+1)-th of the model, and the node gets its share of
	// the restores from the image. 0 means one node.
	Nodes, Rank int
	// Current is the plan in effect and Since when it last changed.
	Current Plan
	Since   time.Time
}

// Plan is what the node keeps ready for one model.
type Plan struct {
	Standby int
	Cache   bool
	Reason  string
}

// Input is everything one planning round needs.
type Input struct {
	// Budget is the host memory for standbys and cached images.
	Budget int64
	Models []Model
	// Now and LastChange, the time of the last change on the node.
	Now, LastChange time.Time
}

// Settings of the hysteresis.
type Settings struct {
	// Interval is the minimum time between two changes on a node.
	Interval time.Duration
	// MinAge is how long a unit stays before a better one may replace it.
	MinAge time.Duration
	// Replace is the factor of value per byte a new unit needs to replace an
	// existing one.
	Replace float64
}

// DefaultSettings are one change per minute, ten minutes minimum age and a
// factor of 1.5.
var DefaultSettings = Settings{Interval: time.Minute, MinAge: 10 * time.Minute, Replace: 1.5}

// unit is one standby or one cached image of a model.
type unit struct {
	model int
	cache bool
	value float64 // seconds of waiting saved per hour
	bytes int64
}

func (u unit) perByte() float64 {
	if u.bytes <= 0 {
		return u.value
	}
	return u.value / float64(u.bytes)
}

// atLeast is P(D ≥ k) from the ramp-up counts. Without history one replica
// is assumed.
func (m *Model) atLeast(k int) float64 {
	if k <= 1 {
		return 1
	}
	total, n := 0, 0
	for i, c := range m.RampUp {
		total += c
		if i+1 >= k {
			n += c
		}
	}
	if total == 0 {
		return 0
	}
	return float64(n) / float64(total)
}

// served is w(k): the first replica serves every request of the first
// minute, later ones a share of them.
func (m *Model) served(k int) float64 {
	r := max(m.RampRequests, 1)
	if k <= 1 {
		return r
	}
	return r / float64(k)
}

func (m *Model) fallback(cache bool) float64 {
	if cache {
		return m.CachedSeconds
	}
	return m.DiskSeconds
}

func (m *Model) nodes() int { return max(m.Nodes, 1) }

// global is the place of the k-th standby of this node among all standbys
// of the model.
func (m *Model) global(k int) int { return (k-1)*m.nodes() + m.Rank + 1 }

// standbyValue is the value of the k-th standby, given whether the image is
// cached.
func (m *Model) standbyValue(k int, cache bool) float64 {
	saved := m.fallback(cache) - m.StandbySeconds
	if saved <= 0 {
		return 0
	}
	g := m.global(k)
	return m.DemandRate * m.atLeast(g) * m.served(g) * saved * m.Priority
}

// cacheValue is the value of the cached image when the node has the given
// standbys: every replica beyond the standbys of all nodes restores from an
// image, and this node takes its share of them.
func (m *Model) cacheValue(standby int) float64 {
	saved := m.DiskSeconds - m.CachedSeconds
	if saved <= 0 {
		return 0
	}
	v := 0.0
	from := standby*m.nodes() + 1
	for k := from; k <= max(from, len(m.RampUp)); k++ {
		v += m.atLeast(k) * m.served(k)
	}
	return m.DemandRate * v * saved * m.Priority / float64(m.nodes())
}

// state is a plan of all models with its cost.
type state struct {
	models []Model
	plans  []Plan
}

func (s *state) bytes() int64 {
	var b int64
	for i, p := range s.plans {
		b += int64(p.Standby) * s.models[i].StandbyBytes
		if p.Cache {
			b += s.models[i].ImageBytes
		}
	}
	return b
}

// next is the next unit worth adding to model i, or false.
func (s *state) next(i int) []unit {
	m, p := &s.models[i], s.plans[i]
	var out []unit
	if p.Standby < m.MaxStandby && m.Priority > 0 {
		out = append(out, unit{model: i, value: m.standbyValue(p.Standby+1, p.Cache), bytes: m.StandbyBytes})
	}
	if !p.Cache && m.Priority > 0 {
		out = append(out, unit{model: i, cache: true, value: m.cacheValue(p.Standby), bytes: m.ImageBytes})
	}
	return out
}

// last is the unit that removing would lose least, among those above the
// minimum, or false.
func (s *state) last(i int) []unit {
	m, p := &s.models[i], s.plans[i]
	var out []unit
	if p.Standby > m.MinStandby {
		out = append(out, unit{model: i, value: m.standbyValue(p.Standby, p.Cache), bytes: m.StandbyBytes})
	}
	if p.Cache {
		out = append(out, unit{model: i, cache: true, value: m.cacheValue(p.Standby), bytes: m.ImageBytes})
	}
	return out
}

func (s *state) apply(u unit, add bool) {
	p := &s.plans[u.model]
	switch {
	case u.cache:
		p.Cache = add
	case add:
		p.Standby++
	default:
		p.Standby--
	}
}

// Ideal is the plan without hysteresis: minimums first, then the most
// valuable units per byte while the budget lasts.
func Ideal(in Input) []Plan {
	s := &state{models: in.Models, plans: make([]Plan, len(in.Models))}
	for i, m := range in.Models {
		if m.HasImage {
			s.plans[i].Standby = m.MinStandby
		}
	}
	for {
		var best *unit
		for i, m := range s.models {
			if !m.HasImage {
				continue
			}
			for _, u := range s.next(i) {
				if u.value <= 0 || s.bytes()+u.bytes > in.Budget {
					continue
				}
				if best == nil || u.perByte() > best.perByte() {
					best = &u
				}
			}
		}
		if best == nil {
			return s.plans
		}
		s.apply(*best, true)
	}
}

// Decide returns the plan of every model after one planning round, and
// whether it changed.
func Decide(in Input, st Settings) ([]Plan, bool) {
	ideal := Ideal(in)
	s := &state{models: in.Models, plans: make([]Plan, len(in.Models))}
	for i, m := range in.Models {
		p := Plan{Standby: m.Current.Standby, Cache: m.Current.Cache}
		if !m.HasImage {
			p = Plan{}
		}
		p.Standby = max(min(p.Standby, m.MaxStandby), min(m.MinStandby, m.MaxStandby))
		if !m.HasImage {
			p.Standby = 0
		}
		s.plans[i] = p
	}
	// Bounds and the budget are enforced at once.
	changed := false
	for i := range s.plans {
		if s.plans[i].Standby != in.Models[i].Current.Standby || s.plans[i].Cache != in.Models[i].Current.Cache {
			changed = true
			s.plans[i].Reason = "bounds of the model"
		}
	}
	for s.bytes() > in.Budget {
		u, ok := s.cheapest(in, time.Time{})
		if !ok {
			break
		}
		s.apply(u, false)
		s.plans[u.model].Reason = "over the memory budget"
		changed = true
	}
	if changed || in.Now.Sub(in.LastChange) < st.Interval {
		return s.withReasons(in), changed
	}
	// At most one step towards the ideal plan.
	var adds []unit
	for i := range s.plans {
		p, want := s.plans[i], ideal[i]
		for _, u := range s.next(i) {
			if (u.cache && want.Cache) || (!u.cache && want.Standby > p.Standby) {
				adds = append(adds, u)
			}
		}
	}
	sort.SliceStable(adds, func(a, b int) bool { return adds[a].perByte() > adds[b].perByte() })
	for _, add := range adds {
		if s.bytes()+add.bytes <= in.Budget {
			s.apply(add, true)
			s.plans[add.model].Reason = reason(in.Models[add.model], add, "added")
			return s.withReasons(in), true
		}
		rm, ok := s.cheapest(in, in.Now.Add(-st.MinAge))
		if !ok || rm.model == add.model || add.perByte() < st.Replace*rm.perByte() {
			continue
		}
		s.apply(rm, false)
		if s.bytes()+add.bytes > in.Budget {
			s.apply(rm, true)
			continue
		}
		s.apply(add, true)
		s.plans[rm.model].Reason = reason(in.Models[rm.model], rm, "given to "+in.Models[add.model].Name)
		s.plans[add.model].Reason = reason(in.Models[add.model], add, "added")
		return s.withReasons(in), true
	}
	// Units without value go once they are old enough. Units of some value
	// stay until a clearly better one replaces them.
	for i := range s.plans {
		if in.Now.Sub(in.Models[i].Since) < st.MinAge {
			continue
		}
		for _, u := range s.last(i) {
			if u.value <= 0 {
				s.apply(u, false)
				s.plans[i].Reason = "no demand"
				return s.withReasons(in), true
			}
		}
	}
	return s.withReasons(in), false
}

// cheapest is the unit of least value per byte among models whose plan is
// older than before; a zero before allows every model.
func (s *state) cheapest(in Input, before time.Time) (unit, bool) {
	var best *unit
	for i := range s.plans {
		if !before.IsZero() && in.Models[i].Since.After(before) {
			continue
		}
		for _, u := range s.last(i) {
			if best == nil || u.perByte() < best.perByte() {
				best = &u
			}
		}
	}
	if best == nil {
		return unit{}, false
	}
	return *best, true
}

// withReasons keeps the reasons of unchanged plans.
func (s *state) withReasons(in Input) []Plan {
	out := slices.Clone(s.plans)
	for i := range out {
		if out[i].Reason == "" {
			out[i].Reason = in.Models[i].Current.Reason
		}
	}
	return out
}

func reason(m Model, u unit, what string) string {
	kind := "standby"
	if u.cache {
		kind = "cached image"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s: saves %.0f s per hour, %.1f demand events per hour", kind, what, u.value, m.DemandRate)
	return b.String()
}
