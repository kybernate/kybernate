// Package scheduler chooses the node for the next replica of a model.
//
// Every node builds its own image of a model, so a replica can only start
// where an image is ready. Starting one costs
//
//	T(n) = t_source(n) + t_wait(n) + t_room(n)
//
// seconds: the time from the fastest source on the node (a standby, the
// image in the page cache or on disk, or a build followed by the image), the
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

// Action is how a replica starts on a node.
type Action string

const (
	// FromStandby resumes a standby.
	FromStandby Action = "Standby"
	// FromCache restores the image from the page cache.
	FromCache Action = "Cache"
	// FromDisk restores the image from disk.
	FromDisk Action = "Disk"
	// Build builds the image on the node first.
	Build Action = "Build"
)

// Times are the seconds to a ready replica from each source.
type Times struct {
	Standby, Cache, Disk, Build float64
}

// DefaultTimes are used until a model has measurements.
var DefaultTimes = Times{Standby: 5, Cache: 15, Disk: 30, Build: 300}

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
	return t
}

// Node is what the scheduler knows about one node of the placement.
type Node struct {
	Name string
	// Ready reports that the node has an image of the current template.
	Ready bool
	// Building reports that a build runs on the node.
	Building bool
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
}

// Choice is a node and how a replica would start there.
type Choice struct {
	Node    string
	Action  Action
	Seconds float64
}

// Input is a model's request for a replica.
type Input struct {
	Nodes []Node
	// GPUs is the number of GPUs a replica needs.
	GPUs  int
	Times Times
	// AllowBuild lets the scheduler choose a node without an image, when no
	// node with one has room.
	AllowBuild bool
}

// Place returns the possible starts, the best first. It is empty when no
// node can take a replica now.
func Place(in Input) []Choice {
	t := in.Times.orDefault()
	type cand struct {
		Choice
		replicas int
	}
	var ready, build []cand
	for _, n := range in.Nodes {
		if n.BackingOff || (n.MaxReplicas > 0 && n.Replicas >= n.MaxReplicas) {
			continue
		}
		room := 0.0
		switch {
		case n.FreeGPUs >= in.GPUs:
		case n.FreeGPUs+n.FreeableGPUs >= in.GPUs:
			room = n.EvictSeconds
		default:
			continue
		}
		wait := float64(n.Queued) * t.Disk
		switch {
		case n.Ready:
			c := cand{Choice{Node: n.Name, Action: FromDisk, Seconds: t.Disk}, n.Replicas}
			if n.Standby {
				c.Action, c.Seconds = FromStandby, t.Standby
			} else if n.Cached {
				c.Action, c.Seconds = FromCache, t.Cache
			}
			c.Seconds += wait + room
			ready = append(ready, c)
		case !n.Building && in.AllowBuild:
			build = append(build, cand{Choice{Node: n.Name, Action: Build, Seconds: t.Build + t.Disk + wait + room}, n.Replicas})
		}
	}
	// A build only when no node with an image can take the replica.
	cands := ready
	if len(cands) == 0 {
		cands = build
	}
	if len(cands) == 0 {
		return nil
	}
	slices.SortStableFunc(cands, func(a, b cand) int {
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
	out = append(out, cands[best].Choice)
	for i, c := range cands {
		if i != best {
			out = append(out, c.Choice)
		}
	}
	return out
}
