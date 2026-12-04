package scheduler

import "testing"

func names(cs []Choice) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Node+":"+string(c.Action))
	}
	return out
}

func TestPlace(t *testing.T) {
	times := Times{Standby: 5, Cache: 14, Disk: 26, Build: 200}
	for _, c := range []struct {
		name  string
		in    Input
		first string
		count int
	}{
		{"standby beats disk", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 2},
			{Name: "b", Ready: true, FreeGPUs: 2, Standby: true},
		}}, "b:Standby", 2},
		{"cache beats disk", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 2},
			{Name: "b", Ready: true, FreeGPUs: 2, Cached: true},
		}}, "b:Cache", 2},
		{"free GPUs beat ending another model", Input{GPUs: 2, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeableGPUs: 2, EvictSeconds: 10},
			{Name: "b", Ready: true, FreeGPUs: 2},
		}}, "b:Disk", 2},
		{"no room is no choice", Input{GPUs: 2, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1},
			{Name: "b", Ready: true, FreeGPUs: 1, FreeableGPUs: 1, EvictSeconds: 3},
		}}, "b:Disk", 1},
		{"a fetch beats a build", Input{GPUs: 1, Times: times, AllowBuild: true, Nodes: []Node{
			{Name: "a", Ready: true},
			{Name: "b", FreeGPUs: 1},
			{Name: "c", FreeGPUs: 1, Fetchable: true},
		}}, "c:Fetch", 2},
		{"a node with an image beats a fetch", Input{GPUs: 1, Times: times, AllowBuild: true, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1},
			{Name: "c", FreeGPUs: 1, Fetchable: true},
		}}, "a:Disk", 1},
		{"spread over nodes when equal", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1, Replicas: 1},
			{Name: "b", Ready: true, FreeGPUs: 1},
		}}, "b:Disk", 2},
		{"spread only within ten percent", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1, Replicas: 1, Cached: true},
			{Name: "b", Ready: true, FreeGPUs: 1},
		}}, "a:Cache", 2},
		{"queued starts count", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1, Standby: true, Queued: 1},
			{Name: "b", Ready: true, FreeGPUs: 1, Cached: true},
		}}, "b:Cache", 2},
		{"limit per node", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 4, Replicas: 2, MaxReplicas: 2},
		}}, "", 0},
		{"backoff excludes", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "a", Ready: true, FreeGPUs: 1, BackingOff: true},
			{Name: "b", Ready: true, FreeableGPUs: 1, EvictSeconds: 5},
		}}, "b:Disk", 1},
		{"build only when no image node has room", Input{GPUs: 1, Times: times, AllowBuild: true, Nodes: []Node{
			{Name: "a", Ready: true},
			{Name: "b", FreeGPUs: 1},
			{Name: "c", FreeGPUs: 1, Building: true},
		}}, "b:Build", 1},
		{"no build when an image node has room", Input{GPUs: 1, Times: times, AllowBuild: true, Nodes: []Node{
			{Name: "a", Ready: true, FreeableGPUs: 1, EvictSeconds: 60},
			{Name: "b", FreeGPUs: 1},
		}}, "a:Disk", 1},
		{"no build unless allowed", Input{GPUs: 1, Times: times, Nodes: []Node{
			{Name: "b", FreeGPUs: 1},
		}}, "", 0},
	} {
		got := Place(c.in)
		if len(got) != c.count {
			t.Errorf("%s: %v", c.name, names(got))
			continue
		}
		if c.count > 0 && names(got)[0] != c.first {
			t.Errorf("%s: first %s, want %s (%v)", c.name, names(got)[0], c.first, names(got))
		}
	}
}

func TestDefaultTimes(t *testing.T) {
	got := Place(Input{GPUs: 1, Nodes: []Node{{Name: "a", Ready: true, FreeGPUs: 1}}})
	if len(got) != 1 || got[0].Seconds != DefaultTimes.Disk {
		t.Fatalf("%+v", got)
	}
}

func TestEvaluate(t *testing.T) {
	times := Times{Standby: 5, Cache: 14, Disk: 26, Build: 200}
	in := Input{GPUs: 1, Times: times, Nodes: []Node{
		{Name: "standby", Ready: true, Standby: true, FreeGPUs: 1},
		{Name: "evict", Ready: true, FreeableGPUs: 1, EvictSeconds: 3},
		{Name: "full", Ready: true},
		{Name: "limit", Ready: true, FreeGPUs: 1, Replicas: 1, MaxReplicas: 1},
		{Name: "building", Building: true, FreeGPUs: 1},
		{Name: "new", FreeGPUs: 1},
		{Name: "cordoned", Unavailable: "the node is cordoned", Ready: true, FreeGPUs: 1},
		{Name: "fast", Ready: true, FreeGPUs: 1, Times: Times{Disk: 9}},
	}}
	want := map[string]struct {
		a         Action
		seconds   float64
		startable bool
	}{
		"standby": {FromStandby, 5, true}, "evict": {FromDisk, 29, true}, "full": {NoRoom, 0, false},
		"limit": {Limit, 0, false}, "building": {Building, 0, false}, "new": {Build, 226, false},
		"cordoned": {Unavailable, 0, false}, "fast": {FromDisk, 9, true},
	}
	for _, e := range Evaluate(in) {
		w := want[e.Node]
		if e.Action != w.a || e.Seconds != w.seconds || e.Startable != w.startable {
			t.Errorf("%s: %+v, want %+v", e.Node, e, w)
		}
		if !e.Startable && e.Reason == "" {
			t.Errorf("%s: no reason", e.Node)
		}
	}
}
