package planner

import (
	"testing"
	"time"
)

const gb = int64(1) << 30

func model(name string, rate float64, ramp []int, requests float64) Model {
	return Model{
		Name: name, Priority: 1, MaxStandby: 4, DemandRate: rate, RampUp: ramp, RampRequests: requests,
		StandbySeconds: 5, CachedSeconds: 15, DiskSeconds: 60,
		StandbyBytes: 30 * gb, ImageBytes: 40 * gb, HasImage: true,
	}
}

func bytesOf(ms []Model, ps []Plan) int64 {
	s := &state{models: ms, plans: ps}
	return s.bytes()
}

// The busy model with large bursts gets several standbys, more than a model
// with steady single replicas, and the rarely used one gets memory only when
// the others have what saves them time. The budget holds.
func TestIdealSharesTheBudgetByValue(t *testing.T) {
	ms := []Model{
		model("busy", 20, []int{2, 3, 5}, 40),
		model("normal", 4, []int{10}, 5),
		model("rare", 0.2, []int{1}, 1),
	}
	in := Input{Budget: 130 * gb, Models: ms}
	p := Ideal(in)
	if p[0].Standby != 3 || p[1].Standby != 1 {
		t.Errorf("busy %+v, normal %+v: want 3 and 1 standbys", p[0], p[1])
	}
	if p[2].Standby != 0 || p[2].Cache {
		t.Errorf("rare model: %+v, want nothing within the budget", p[2])
	}
	if p[0].Standby <= p[1].Standby {
		t.Errorf("busy %+v should have more standbys than normal %+v", p[0], p[1])
	}
	if b := bytesOf(ms, p); b > in.Budget {
		t.Errorf("plan uses %d GiB of %d GiB", b/gb, in.Budget/gb)
	}
	// With more memory the rare model gets some, the others keep theirs.
	in.Budget = 200 * gb
	if p := Ideal(in); p[0].Standby != 3 || p[1].Standby != 1 || p[2].Standby+boolInt(p[2].Cache) == 0 {
		t.Errorf("with more memory: %+v", p)
	}
}

// Without standbys the cached image is worth something; behind enough
// standbys it is not.
func TestCacheValueFallsWithStandbys(t *testing.T) {
	m := model("m", 2, []int{1, 1}, 4)
	if m.cacheValue(0) <= m.cacheValue(1) || m.cacheValue(2) != 0 {
		t.Fatalf("cache values %v %v %v", m.cacheValue(0), m.cacheValue(1), m.cacheValue(2))
	}
}

func TestIdealKeepsMinimumsAndSkipsModelsWithoutImage(t *testing.T) {
	a := model("pinned", 0, nil, 0)
	a.MinStandby, a.Priority = 1, 0
	b := model("new", 50, []int{1}, 10)
	b.HasImage = false
	p := Ideal(Input{Budget: 100 * gb, Models: []Model{a, b}})
	if p[0].Standby != 1 || p[0].Cache {
		t.Errorf("pinned: %+v", p[0])
	}
	if p[1].Standby != 0 || p[1].Cache {
		t.Errorf("model without image: %+v", p[1])
	}
}

func TestDecideAddsOneUnitPerInterval(t *testing.T) {
	now := time.Now()
	ms := []Model{model("a", 10, []int{1, 1}, 10)}
	ms[0].Since = now.Add(-time.Hour)
	in := Input{Budget: 200 * gb, Models: ms, Now: now, LastChange: now.Add(-2 * time.Minute)}
	p, changed := Decide(in, DefaultSettings)
	if !changed || p[0].Standby+boolInt(p[0].Cache) != 1 {
		t.Fatalf("first round: %+v changed=%v, want exactly one unit", p[0], changed)
	}
	ms[0].Current, ms[0].Since = p[0], now
	in.LastChange = now
	in.Now = now.Add(30 * time.Second)
	if p2, changed := Decide(in, DefaultSettings); changed || p2[0] != p[0] {
		t.Fatalf("change within the interval: %+v", p2[0])
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// A new model replaces an existing standby only when it is worth clearly
// more and the existing one is old enough.
func TestDecideReplacesWithHysteresis(t *testing.T) {
	now := time.Now()
	old := model("old", 1, []int{1}, 2)
	old.Current = Plan{Standby: 1}
	old.Since = now.Add(-time.Minute)
	hot := model("hot", 30, []int{1}, 20)
	hot.Since = now.Add(-time.Hour)
	in := Input{Budget: 35 * gb, Models: []Model{old, hot}, Now: now, LastChange: now.Add(-5 * time.Minute)}
	p, _ := Decide(in, DefaultSettings)
	if p[0].Standby != 1 || p[1].Standby != 0 {
		t.Fatalf("young standby replaced: %+v", p)
	}
	in.Models[0].Since = now.Add(-time.Hour)
	p, changed := Decide(in, DefaultSettings)
	if !changed || p[0].Standby != 0 || p[1].Standby != 1 {
		t.Fatalf("old standby kept for a far more valuable one: %+v", p)
	}
	// About the same value: no swap.
	twin := model("twin", 1.2, []int{1}, 2)
	twin.Since = now.Add(-time.Hour)
	in.Models = []Model{in.Models[0], twin}
	if p, _ := Decide(in, DefaultSettings); p[0].Standby != 1 || p[1].Standby != 0 {
		t.Fatalf("swap for a similar value: %+v", p)
	}
}

func TestDecideShrinksToTheBudget(t *testing.T) {
	now := time.Now()
	a := model("a", 5, []int{1, 1}, 5)
	a.Current, a.Since = Plan{Standby: 2, Cache: true}, now
	in := Input{Budget: 50 * gb, Models: []Model{a}, Now: now, LastChange: now}
	p, changed := Decide(in, DefaultSettings)
	if !changed || bytesOf(in.Models, p) > in.Budget {
		t.Fatalf("plan %+v over the budget of %d GiB", p[0], in.Budget/gb)
	}
}

func TestDecideDropsUnusedUnitsWhenOldEnough(t *testing.T) {
	now := time.Now()
	a := model("a", 0, []int{1}, 1)
	a.Current, a.Since = Plan{Standby: 1}, now.Add(-time.Minute)
	in := Input{Budget: 100 * gb, Models: []Model{a}, Now: now, LastChange: now.Add(-time.Hour)}
	if p, _ := Decide(in, DefaultSettings); p[0].Standby != 1 {
		t.Fatalf("young unit dropped: %+v", p[0])
	}
	in.Models[0].Since = now.Add(-time.Hour)
	if p, changed := Decide(in, DefaultSettings); !changed || p[0].Standby != 0 {
		t.Fatalf("unused unit kept: %+v", p[0])
	}
}

func TestStandbysCountOnAllNodes(t *testing.T) {
	m := Model{Name: "m", Priority: 1, MaxStandby: 4, DemandRate: 10, RampUp: []int{5, 5}, RampRequests: 4,
		StandbySeconds: 5, CachedSeconds: 15, DiskSeconds: 30, HasImage: true}
	// On one node, the second standby is worth less than the first.
	if a, b := m.standbyValue(1, false), m.standbyValue(2, false); !(b < a) || b <= 0 {
		t.Fatalf("one node: %v %v", a, b)
	}
	// On the second of two nodes, the first standby is the model's second.
	m.Nodes, m.Rank = 2, 1
	one := Model{Name: "m", Priority: 1, MaxStandby: 4, DemandRate: 10, RampUp: []int{5, 5}, RampRequests: 4,
		StandbySeconds: 5, CachedSeconds: 15, DiskSeconds: 30, HasImage: true}
	if got, want := m.standbyValue(1, false), one.standbyValue(2, false); got != want {
		t.Fatalf("rank 1 of 2: %v, want %v", got, want)
	}
	// The third standby of the model would need three replicas at once.
	if got := m.standbyValue(2, false); got != 0 {
		t.Fatalf("rank 1 of 2, second standby: %v", got)
	}
}
