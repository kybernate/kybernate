package gateway

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

const (
	hoursPerWeek = 168
	// weeklyWeight is the weight of the latest week in the weekly profile.
	weeklyWeight = 0.3
	// timeWeight is the weight of the latest measurement in the mean times.
	timeWeight = 0.3
	// rampWindow is how long after an activation further replicas count
	// towards its ramp-up.
	rampWindow = time.Minute
	// maxRamp is the largest ramp-up recorded; larger ones count here.
	maxRamp = 8
)

// Times assumed until the first measurement: a standby resumes in seconds,
// a restore from the page cache takes longer and one from disk longest.
const (
	defaultStandbySeconds = 5
	defaultCachedSeconds  = 15
	defaultImageSeconds   = 60
)

// decayRate is an event rate with exponential decay.
type decayRate struct {
	v        float64 // events per second at t
	t        time.Time
	halfLife time.Duration
}

func (d *decayRate) at(now time.Time) float64 {
	if d.t.IsZero() {
		return 0
	}
	dt := now.Sub(d.t).Seconds()
	if dt < 0 {
		dt = 0
	}
	return d.v * math.Exp(-math.Ln2*dt/d.halfLife.Seconds())
}

func (d *decayRate) add(now time.Time) {
	d.v = d.at(now) + math.Ln2/d.halfLife.Seconds()
	d.t = now
}

func (d *decayRate) set(perSecond float64, now time.Time) {
	d.v, d.t = perSecond, now
}

// ramp is the open window after an activation.
type ramp struct {
	start    time.Time
	replicas int
	requests int
}

// stats is what the gateway learns about the demand for one model.
type stats struct {
	rate, rateLong, demand decayRate
	weekly                 [hoursPerWeek]float64
	hour                   time.Time // start of the hour being counted
	hourCount              float64
	rampUp                 []int32
	rampRequests           float64
	open                   *ramp
	standby, image, cached float64
	build                  float64
	fetch                  float64
	standbyBytes           int64
	dirty                  bool
	// nodes are the start times per node.
	nodes map[string]*nodeTimes
}

// nodeTimes are the measured start times of a model on one node.
type nodeTimes struct {
	standby, image, cached, build float64
	updated                       time.Time
}

// maxNodeTimes limits the nodes with times of their own in the status.
const maxNodeTimes = 16

func (s *stats) node(name string, now time.Time) *nodeTimes {
	if name == "" {
		return &nodeTimes{}
	}
	if s.nodes == nil {
		s.nodes = map[string]*nodeTimes{}
	}
	n := s.nodes[name]
	if n == nil {
		n = &nodeTimes{}
		s.nodes[name] = n
	}
	n.updated = now
	return n
}

func newStats(now time.Time) *stats {
	return &stats{
		rate:     decayRate{halfLife: 5 * time.Minute},
		rateLong: decayRate{halfLife: 6 * time.Hour},
		demand:   decayRate{halfLife: time.Hour},
		hour:     now.UTC().Truncate(time.Hour),
	}
}

// hourOfWeek is the index of the hour in the weekly profile, Monday 00:00
// UTC being 0.
func hourOfWeek(t time.Time) int {
	t = t.UTC()
	day := (int(t.Weekday()) + 6) % 7
	return day*24 + t.Hour()
}

// roll moves the hour being counted forward to now, folding finished hours
// into the weekly profile.
func (s *stats) roll(now time.Time) {
	cur := now.UTC().Truncate(time.Hour)
	for i := 0; s.hour.Before(cur) && i < hoursPerWeek; i++ {
		h := hourOfWeek(s.hour)
		s.weekly[h] = (1-weeklyWeight)*s.weekly[h] + weeklyWeight*s.hourCount
		s.hourCount = 0
		s.hour = s.hour.Add(time.Hour)
	}
	s.hour = cur
}

func (s *stats) closeRamp(now time.Time) {
	if s.open == nil || now.Sub(s.open.start) < rampWindow {
		return
	}
	n := min(s.open.replicas, maxRamp)
	for len(s.rampUp) < n {
		s.rampUp = append(s.rampUp, 0)
	}
	s.rampUp[n-1]++
	if s.rampRequests == 0 {
		s.rampRequests = float64(s.open.requests)
	} else {
		s.rampRequests = (1-timeWeight)*s.rampRequests + timeWeight*float64(s.open.requests)
	}
	s.open = nil
	s.dirty = true
}

// request records an arriving request.
func (s *stats) request(now time.Time) {
	s.closeRamp(now)
	s.rate.add(now)
	s.rateLong.add(now)
	if s.open != nil {
		s.open.requests++
	}
	s.dirty = true
}

// demandEvent records that the model needed another replica.
func (s *stats) demandEvent(now time.Time, first bool) {
	s.closeRamp(now)
	s.roll(now)
	s.demand.add(now)
	s.hourCount++
	switch {
	case first:
		s.open = &ramp{start: now, replicas: 1}
	case s.open != nil:
		s.open.replicas++
	}
	s.dirty = true
}

func mean(cur, x float64) float64 {
	if cur == 0 {
		return x
	}
	return (1-timeWeight)*cur + timeWeight*x
}

// activated records the time to a ready replica on a node.
func (s *stats) activated(node string, source v1alpha1.ActivationSource, cached bool, seconds float64) {
	n := s.node(node, time.Now())
	switch {
	case source == v1alpha1.SourceStandby:
		s.standby = mean(s.standby, seconds)
		n.standby = mean(n.standby, seconds)
	case cached:
		s.cached = mean(s.cached, seconds)
		n.cached = mean(n.cached, seconds)
	default:
		s.image = mean(s.image, seconds)
		n.image = mean(n.image, seconds)
	}
	s.dirty = true
}

// built records the time a build on a node took, from the start of its
// pod to the written image.
// fetched records the time a fetch of the image from the registry took.
func (s *stats) fetched(seconds float64) {
	s.fetch = mean(s.fetch, seconds)
	s.dirty = true
}

func (s *stats) built(node string, seconds float64) {
	s.build = mean(s.build, seconds)
	n := s.node(node, time.Now())
	n.build = mean(n.build, seconds)
	s.dirty = true
}

// expected is the expected number of demand events in the next hour: the
// larger of the recent rate and the weekly profile of the coming hour, so
// that a known rush is prepared for before it starts.
func (s *stats) expected(now time.Time) float64 {
	s.roll(now)
	return math.Max(s.demand.at(now)*3600, s.weekly[hourOfWeek(now.Add(time.Hour))])
}

// timesOn are the start times on a node, the means of the model where the
// node has no measurement yet, and the build time.
func (s *stats) timesOn(node string) (standby, cached, image, build float64) {
	standby, cached, image = s.times()
	build = s.build
	n := s.nodes[node]
	if n == nil {
		return
	}
	if n.standby > 0 {
		standby = n.standby
	}
	if n.cached > 0 {
		cached = n.cached
	}
	if n.image > 0 {
		image = n.image
	}
	if n.build > 0 {
		build = n.build
	}
	return
}

func (s *stats) times() (standby, cached, image float64) {
	standby, cached, image = s.standby, s.cached, s.image
	if standby == 0 {
		standby = defaultStandbySeconds
	}
	if cached == 0 {
		cached = defaultCachedSeconds
	}
	if image == 0 {
		image = math.Max(defaultImageSeconds, cached)
	}
	return
}

func formatFloat(f float64) string {
	return strconv.FormatFloat(f, 'f', 4, 64)
}

func parseFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}

// tick closes a ramp-up window that has passed, so that it is written even
// when no request follows it.
func (s *stats) tick(now time.Time) {
	s.closeRamp(now)
}

// export returns the statistics for the status of the Model.
func (s *stats) export(now time.Time) v1alpha1.ModelStats {
	s.closeRamp(now)
	s.roll(now)
	out := v1alpha1.ModelStats{
		RequestRate:     formatFloat(s.rate.at(now)),
		RequestRateLong: formatFloat(s.rateLong.at(now)),
		DemandRate:      formatFloat(s.demand.at(now) * 3600),
		RampUp:          append([]int32(nil), s.rampUp...),
		StandbyBytes:    s.standbyBytes,
		UpdateTime:      &metav1.Time{Time: now},
	}
	if s.rampRequests > 0 {
		out.RampRequests = formatFloat(s.rampRequests)
	}
	nonZero := false
	weekly := make([]int32, hoursPerWeek)
	for i, v := range s.weekly {
		weekly[i] = int32(math.Round(v * 1000))
		nonZero = nonZero || weekly[i] != 0
	}
	if nonZero {
		out.WeeklyDemand = weekly
	}
	if s.standby > 0 {
		out.StandbySeconds = formatFloat(s.standby)
	}
	if s.image > 0 {
		out.ImageSeconds = formatFloat(s.image)
	}
	if s.cached > 0 {
		out.CachedImageSeconds = formatFloat(s.cached)
	}
	if s.fetch > 0 {
		out.FetchSeconds = formatFloat(s.fetch)
	}
	if s.build > 0 {
		out.BuildSeconds = formatFloat(s.build)
	}
	names := make([]string, 0, len(s.nodes))
	for n := range s.nodes {
		names = append(names, n)
	}
	// The nodes measured last stay.
	slices.SortFunc(names, func(a, b string) int { return s.nodes[b].updated.Compare(s.nodes[a].updated) })
	if len(names) > maxNodeTimes {
		for _, n := range names[maxNodeTimes:] {
			delete(s.nodes, n)
		}
		names = names[:maxNodeTimes]
	}
	slices.SortFunc(names, strings.Compare)
	for _, name := range names {
		n := s.nodes[name]
		ns := v1alpha1.ModelNodeStats{Name: name}
		if n.standby > 0 {
			ns.StandbySeconds = formatFloat(n.standby)
		}
		if n.cached > 0 {
			ns.CachedImageSeconds = formatFloat(n.cached)
		}
		if n.image > 0 {
			ns.ImageSeconds = formatFloat(n.image)
		}
		if n.build > 0 {
			ns.BuildSeconds = formatFloat(n.build)
		}
		out.Nodes = append(out.Nodes, ns)
	}
	s.dirty = false
	return out
}

// load restores statistics from the status of the Model, after a restart
// of the gateway.
func (s *stats) load(in v1alpha1.ModelStats, now time.Time) {
	at := now
	if in.UpdateTime != nil {
		at = in.UpdateTime.Time
	}
	s.rate.set(parseFloat(in.RequestRate), at)
	s.rateLong.set(parseFloat(in.RequestRateLong), at)
	s.demand.set(parseFloat(in.DemandRate)/3600, at)
	for i := 0; i < hoursPerWeek && i < len(in.WeeklyDemand); i++ {
		s.weekly[i] = float64(in.WeeklyDemand[i]) / 1000
	}
	s.rampUp = append([]int32(nil), in.RampUp...)
	s.rampRequests = parseFloat(in.RampRequests)
	s.standby = parseFloat(in.StandbySeconds)
	s.image = parseFloat(in.ImageSeconds)
	s.cached = parseFloat(in.CachedImageSeconds)
	s.build = parseFloat(in.BuildSeconds)
	s.fetch = parseFloat(in.FetchSeconds)
	s.nodes = map[string]*nodeTimes{}
	for i, n := range in.Nodes {
		// Keep the order of the status as the order of age.
		s.nodes[n.Name] = &nodeTimes{
			standby: parseFloat(n.StandbySeconds), cached: parseFloat(n.CachedImageSeconds),
			image: parseFloat(n.ImageSeconds), build: parseFloat(n.BuildSeconds),
			updated: at.Add(time.Duration(i) * time.Millisecond),
		}
	}
	s.standbyBytes = in.StandbyBytes
	s.hour = now.UTC().Truncate(time.Hour)
}
