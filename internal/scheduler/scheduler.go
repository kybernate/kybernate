// Package scheduler chooses the node for the next replica of a model.
//
// Every node builds its own image of a model, so a replica can only start
// where an image is ready. Starting one costs
//
//	T(n) = t_source(n) + t_wait(n) + t_room(n)
//
// seconds: the time from the fastest source on the node (a standby, the
// image in the page cache or on disk, the image fetched from the registry or
// a build, each followed by a restore from the image), the
// time other starts queued on the node take first, and the time to end
// replicas of other models for their GPUs. The node with the least T wins;
// nodes within ten percent of it count as equal, and among those the one
// with fewer replicas of the model wins, so that a model spreads over its
// nodes and losing one node loses only a part of it.
package scheduler

import (
	"cmp"
	"slices"
)

// Action is how a replica starts on a node, or why it cannot start there.
type Action string

const (
	// FromStandby resumes a standby.
	FromStandby Action = "Standby"
	// FromCache restores the image from the page cache.
	FromCache Action = "Cache"
	// FromDisk restores the image from disk.
	FromDisk Action = "Disk"
	// Fetch fetches the image of a node with the same profile from the
	// registry first.
	Fetch Action = "Fetch"
	// Build builds the image on the node first.
	Build Action = "Build"
	// Building means the node's image is being built.
	Building Action = "Building"
	// NoRoom means the GPUs of the node are taken and nothing can end.
	NoRoom Action = "NoRoom"
	// Limit means the node runs MaxReplicas replicas of the model.
	Limit Action = "Limit"
	// Unavailable means the node takes no new pods of the model.
	Unavailable Action = "Unavailable"
)

// Times are the seconds to a ready replica from each source.
type Times struct {
	Standby, Cache, Disk, Fetch, Build float64
}

// DefaultTimes are used until a model has measurements.
var DefaultTimes = Times{Standby: 5, Cache: 15, Disk: 30, Fetch: 60, Build: 300}

// orDefault fills times that were not measured yet.
func (t Times) orDefault() Times {
	if t.Standby <= 0 {
		t.Standby = DefaultTimes.Standby
	}
	if t.Cache <= 0 {
		t.Cache = max(DefaultTimes.Cache, t.Standby)
	}
	if t.Disk <= 0 {
		t.Disk = max(DefaultTimes.Disk, t.Cache)
	}
	if t.Build <= 0 {
		t.Build = DefaultTimes.Build
	}
	if t.Fetch <= 0 {
		t.Fetch = min(DefaultTimes.Fetch, t.Build)
	}
	return t
}

// or fills the times t lacks from d.
func (t Times) or(d Times) Times {
	if t.Standby <= 0 {
		t.Standby = d.Standby
	}
	if t.Cache <= 0 {
		t.Cache = d.Cache
	}
	if t.Disk <= 0 {
		t.Disk = d.Disk
	}
	if t.Build <= 0 {
		t.Build = d.Build
	}
	if t.Fetch <= 0 {
		t.Fetch = d.Fetch
	}
	return t
}

// Node is what the scheduler knows about one node of the placement.
type Node struct {
	Name string
	// Unavailable tells why the node takes no new pods of the model, or is
	// empty.
	Unavailable string
	// Ready reports that the node has an image of the current template.
	Ready bool
	// Building reports that a build or a fetch runs on the node.
	Building bool
	// Fetchable reports that the registry has the image for the node's
	// profile, so the node fetches it instead of building.
	Fetchable bool
	// Standby reports that a standby of the model waits on the node.
	Standby bool
	// Cached reports that the image is in the page cache.
	Cached bool
	// Queued is the number of starts queued or running on the node's worker.
	Queued int
	// FreeGPUs are the pool GPUs nobody holds; FreeableGPUs those held by
	// replicas of other models that may end.
	FreeGPUs, FreeableGPUs int
	// EvictSeconds is the cost of ending the replicas that free enough GPUs.
	EvictSeconds float64
	// Replicas is the number of replicas of the model on the node, and
	// MaxReplicas their limit, 0 for none.
	Replicas, MaxReplicas int
	// BackingOff excludes the node after a failed start.
	BackingOff bool
	// Times are the node's own start times; zero values take those of the
	// input.
	Times Times
}

// Choice is a node and how a replica would start there.
type Choice struct {
	Node    string
	Action  Action
	Seconds float64
}

// Estimate is how a replica would start on a node, or why it cannot.
type Estimate struct {
	Node   string
	Action Action
	// Seconds is the expected time to a ready replica, 0 if none can start.
	Seconds float64
	// Evict tells whether replicas of other models must end.
	Evict bool
	// Reason explains an action that cannot start a replica.
	Reason string
	// Startable reports that a replica can start on the node now.
	Startable bool

	replicas   int
	backingOff bool
}

// Input is a model's request for a replica.
type Input struct {
	Nodes []Node
	// GPUs is the number of GPUs a replica needs.
	GPUs  int
	Times Times
	// AllowBuild lets the scheduler choose a node without an image, to fetch
	// or build one, when no node with an image has room.
	AllowBuild bool
}

// Evaluate estimates for every node, in the order of the input, how a
// replica would start there.
func Evaluate(in Input) []Estimate {
	out := make([]Estimate, 0, len(in.Nodes))
	for _, n := range in.Nodes {
		t := n.Times.or(in.Times).orDefault()
		e := Estimate{Node: n.Name, replicas: n.Replicas, backingOff: n.BackingOff}
		room, fits := 0.0, true
		switch {
		case n.FreeGPUs >= in.GPUs:
		case n.FreeGPUs+n.FreeableGPUs >= in.GPUs:
			room, e.Evict = n.EvictSeconds, true
		default:
			fits = false
		}
		wait := float64(n.Queued) * t.Disk
		switch {
		case n.Unavailable != "":
			e.Action, e.Reason = Unavailable, n.Unavailable
		case !n.Ready && n.Building:
			e.Action, e.Reason = Building, "the image of the node is being built or fetched"
		case n.MaxReplicas > 0 && n.Replicas >= n.MaxReplicas:
			e.Action, e.Reason = Limit, "the node runs the most replicas of the model it may"
		case !fits:
			e.Action = NoRoom
			e.Reason = "the GPUs of the node are taken by replicas that cannot end now"
		case !n.Ready && n.Fetchable:
			e.Action, e.Seconds = Fetch, t.Fetch+t.Disk+wait+room
			e.Startable = in.AllowBuild
			if !in.AllowBuild {
				e.Reason = "the node has no image yet"
			}
		case !n.Ready:
			e.Action, e.Seconds = Build, t.Build+t.Disk+wait+room
			e.Startable = in.AllowBuild
			if !in.AllowBuild {
				e.Reason = "the node has no image yet"
			}
		case n.Standby:
			e.Action, e.Seconds, e.Startable = FromStandby, t.Standby+wait+room, true
		case n.Cached:
			e.Action, e.Seconds, e.Startable = FromCache, t.Cache+wait+room, true
		default:
			e.Action, e.Seconds, e.Startable = FromDisk, t.Disk+wait+room, true
		}
		out = append(out, e)
	}
	return out
}

// Place returns the possible starts, the best first. It is empty when no
// node can take a replica now.
func Place(in Input) []Choice {
	var ready, build []Estimate
	for _, e := range Evaluate(in) {
		if !e.Startable || e.backingOff {
			continue
		}
		if e.Action == Build || e.Action == Fetch {
			build = append(build, e)
		} else {
			ready = append(ready, e)
		}
	}
	// A fetch or a build only when no node with an image can take the
	// replica.
	cands := ready
	if len(cands) == 0 {
		cands = build
	}
	if len(cands) == 0 {
		return nil
	}
	slices.SortStableFunc(cands, func(a, b Estimate) int {
		return cmp.Or(cmp.Compare(a.Seconds, b.Seconds), cmp.Compare(a.Node, b.Node))
	})
	// Among the nodes within ten percent of the best, the one with the
	// fewest replicas of the model goes first.
	best := 0
	for i, c := range cands {
		if c.Seconds > cands[0].Seconds*1.1 {
			break
		}
		if c.replicas < cands[best].replicas {
			best = i
		}
	}
	out := make([]Choice, 0, len(cands))
	out = append(out, Choice{Node: cands[best].Node, Action: cands[best].Action, Seconds: cands[best].Seconds})
	for i, c := range cands {
		if i != best {
			out = append(out, Choice{Node: c.Node, Action: c.Action, Seconds: c.Seconds})
		}
	}
	return out
}
