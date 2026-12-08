package demand

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

func TestStatsRatesDecay(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := NewStats(now)
	for i := range 60 {
		s.Request(now.Add(time.Duration(i) * time.Second))
	}
	r := s.rate.at(now.Add(time.Minute))
	if r < 0.1 || r > 1 {
		t.Fatalf("rate %v after one request per second", r)
	}
	if later := s.rate.at(now.Add(6 * time.Minute)); math.Abs(later-r/2) > r*0.05 {
		t.Fatalf("rate %v five minutes later, want about %v", later, r/2)
	}
}

func TestStatsRampUpAndWeeklyProfile(t *testing.T) {
	mon9 := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC) // a Monday
	s := NewStats(mon9)
	s.DemandEvent(mon9, true)
	s.Request(mon9.Add(time.Second))
	s.Request(mon9.Add(2 * time.Second))
	s.DemandEvent(mon9.Add(10*time.Second), false)
	s.Request(mon9.Add(2 * time.Minute)) // closes the ramp-up window
	if len(s.rampUp) != 2 || s.rampUp[1] != 1 || s.rampRequests != 2 {
		t.Fatalf("ramp-up %v requests %v", s.rampUp, s.rampRequests)
	}
	// The next week at 8:00 the planner expects the Monday 9:00 rush.
	next := mon9.Add(7*24*time.Hour - time.Hour)
	if e := s.Expected(next); e < 0.5 {
		t.Fatalf("expected %v demand events before the weekly rush", e)
	}
	if hourOfWeek(mon9) != 9 {
		t.Fatalf("hour of week %d", hourOfWeek(mon9))
	}
}

func TestStatsSurviveExportAndLoad(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := NewStats(now)
	s.DemandEvent(now, true)
	s.Activated("n1", v1alpha1.SourceStandby, false, 4.8)
	s.Activated("n1", v1alpha1.SourceImage, true, 14)
	out := s.Export(now.Add(2 * time.Minute))
	l := NewStats(now)
	l.Load(out, now.Add(2*time.Minute))
	if l.standby != 4.8 || l.cached != 14 || len(l.rampUp) != 1 {
		t.Fatalf("loaded %+v", l)
	}
	if math.Abs(l.demand.at(now.Add(2*time.Minute))-s.demand.at(now.Add(2*time.Minute))) > 1e-6 {
		t.Fatal("demand rate lost")
	}
	st, c, img := NewStats(now).Times()
	if st != defaultStandbySeconds || c != defaultCachedSeconds || img != defaultImageSeconds {
		t.Fatalf("defaults %v %v %v", st, c, img)
	}
}

// The ramp-up of the last activation is written even when no request
// follows it.
func TestStatsCloseTheRampWithoutRequests(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := NewStats(now)
	s.DemandEvent(now, true)
	_ = s.Export(now.Add(time.Second))
	s.Tick(now.Add(2 * time.Minute))
	if !s.dirty || len(s.rampUp) != 1 {
		t.Fatalf("ramp-up %v dirty %v", s.rampUp, s.dirty)
	}
}

func TestStatsPerNode(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	s := NewStats(now)
	s.Activated("fast", v1alpha1.SourceImage, false, 10)
	s.Activated("slow", v1alpha1.SourceImage, false, 40)
	s.Built("slow", 300)
	if _, _, img, _ := s.TimesOn("fast"); img != 10 {
		t.Fatalf("fast node: %v", img)
	}
	if _, _, img, build := s.TimesOn("slow"); img != 40 || build != 300 {
		t.Fatalf("slow node: %v %v", img, build)
	}
	// A node without measurements takes the means of the model.
	st, _, img, _ := s.TimesOn("new")
	if st != defaultStandbySeconds || img != s.image {
		t.Fatalf("new node: %v %v", st, img)
	}
	out := s.Export(now)
	if len(out.Nodes) != 2 || out.Nodes[0].Name != "fast" || out.Nodes[1].BuildSeconds == "" {
		t.Fatalf("exported %+v", out.Nodes)
	}
	l := NewStats(now)
	l.Load(out, now)
	if _, _, img, _ := l.TimesOn("slow"); img != 40 {
		t.Fatalf("loaded slow node: %v", img)
	}
	for i := range maxNodeTimes + 4 {
		s.Activated(fmt.Sprintf("n%02d", i), v1alpha1.SourceStandby, false, 5)
	}
	if got := len(s.Export(now).Nodes); got != maxNodeTimes {
		t.Fatalf("%d nodes exported, want %d", got, maxNodeTimes)
	}
}
