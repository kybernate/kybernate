package gateway

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

func TestStatsRatesDecay(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := newStats(now)
	for i := range 60 {
		s.request(now.Add(time.Duration(i) * time.Second))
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
	s := newStats(mon9)
	s.demandEvent(mon9, true)
	s.request(mon9.Add(time.Second))
	s.request(mon9.Add(2 * time.Second))
	s.demandEvent(mon9.Add(10*time.Second), false)
	s.request(mon9.Add(2 * time.Minute)) // closes the ramp-up window
	if len(s.rampUp) != 2 || s.rampUp[1] != 1 || s.rampRequests != 2 {
		t.Fatalf("ramp-up %v requests %v", s.rampUp, s.rampRequests)
	}
	// The next week at 8:00 the planner expects the Monday 9:00 rush.
	next := mon9.Add(7*24*time.Hour - time.Hour)
	if e := s.expected(next); e < 0.5 {
		t.Fatalf("expected %v demand events before the weekly rush", e)
	}
	if hourOfWeek(mon9) != 9 {
		t.Fatalf("hour of week %d", hourOfWeek(mon9))
	}
}

func TestStatsSurviveExportAndLoad(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := newStats(now)
	s.demandEvent(now, true)
	s.activated("n1", v1alpha1.SourceStandby, false, 4.8)
	s.activated("n1", v1alpha1.SourceImage, true, 14)
	out := s.export(now.Add(2 * time.Minute))
	l := newStats(now)
	l.load(out, now.Add(2*time.Minute))
	if l.standby != 4.8 || l.cached != 14 || len(l.rampUp) != 1 {
		t.Fatalf("loaded %+v", l)
	}
	if math.Abs(l.demand.at(now.Add(2*time.Minute))-s.demand.at(now.Add(2*time.Minute))) > 1e-6 {
		t.Fatal("demand rate lost")
	}
	st, c, img := newStats(now).times()
	if st != defaultStandbySeconds || c != defaultCachedSeconds || img != defaultImageSeconds {
		t.Fatalf("defaults %v %v %v", st, c, img)
	}
}

// The ramp-up of the last activation is written even when no request
// follows it.
func TestStatsCloseTheRampWithoutRequests(t *testing.T) {
	now := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	s := newStats(now)
	s.demandEvent(now, true)
	_ = s.export(now.Add(time.Second))
	s.tick(now.Add(2 * time.Minute))
	if !s.dirty || len(s.rampUp) != 1 {
		t.Fatalf("ramp-up %v dirty %v", s.rampUp, s.dirty)
	}
}

func TestStatsPerNode(t *testing.T) {
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	s := newStats(now)
	s.activated("fast", v1alpha1.SourceImage, false, 10)
	s.activated("slow", v1alpha1.SourceImage, false, 40)
	s.built("slow", 300)
	if _, _, img, _ := s.timesOn("fast"); img != 10 {
		t.Fatalf("fast node: %v", img)
	}
	if _, _, img, build := s.timesOn("slow"); img != 40 || build != 300 {
		t.Fatalf("slow node: %v %v", img, build)
	}
	// A node without measurements takes the means of the model.
	st, _, img, _ := s.timesOn("new")
	if st != defaultStandbySeconds || img != s.image {
		t.Fatalf("new node: %v %v", st, img)
	}
	out := s.export(now)
	if len(out.Nodes) != 2 || out.Nodes[0].Name != "fast" || out.Nodes[1].BuildSeconds == "" {
		t.Fatalf("exported %+v", out.Nodes)
	}
	l := newStats(now)
	l.load(out, now)
	if _, _, img, _ := l.timesOn("slow"); img != 40 {
		t.Fatalf("loaded slow node: %v", img)
	}
	for i := range maxNodeTimes + 4 {
		s.activated(fmt.Sprintf("n%02d", i), v1alpha1.SourceStandby, false, 5)
	}
	if got := len(s.export(now).Nodes); got != maxNodeTimes {
		t.Fatalf("%d nodes exported, want %d", got, maxNodeTimes)
	}
}
