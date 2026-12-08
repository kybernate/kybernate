package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
)

// summarize sets the phase and message of the model from its nodes.
func summarize(m *v1alpha1.Model, nodes []placed) {
	var building, failed *v1alpha1.ModelNode
	for i := range m.Status.Nodes {
		ns := &m.Status.Nodes[i]
		switch ns.Phase {
		case v1alpha1.ModelReady:
			if m.Status.Phase != v1alpha1.ModelReady {
				m.Status.Phase, m.Status.Message = v1alpha1.ModelReady, ""
			}
			return
		case v1alpha1.ModelBuilding:
			building = ns
		case v1alpha1.ModelFailed:
			failed = ns
		}
	}
	switch {
	case building != nil:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelBuilding, building.Name+": "+building.Message
	case failed != nil:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelFailed, failed.Name+": "+failed.Message
	case len(nodes) == 0:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelUnavailable, "no node of the placement has a Kybernate pool with enough GPUs"
	default:
		m.Status.Phase, m.Status.Message = v1alpha1.ModelPending, ""
		var why []string
		for _, n := range nodes {
			if n.Unavailable != "" {
				why = append(why, n.Name+": "+n.Unavailable)
			}
		}
		if len(why) == len(nodes) {
			m.Status.Phase, m.Status.Message = v1alpha1.ModelUnavailable, strings.Join(why, "; ")
		}
	}
}

// fillStatus writes pods, counts and, at most every StatsInterval, the
// statistics into the status.
func (c *Controller) fillStatus(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	key := client.ObjectKeyFromObject(m)
	u, _ := c.Router.Usage(key)
	draining := map[string]bool{}
	for _, p := range u.Pods {
		draining[p.Pod] = p.Draining
	}
	m.Status.Pods = nil
	m.Status.Replicas, m.Status.Standbys, m.Status.Queued = 0, 0, int32(u.Queued)
	for i := range m.Status.Nodes {
		m.Status.Nodes[i].Replicas, m.Status.Nodes[i].Standbys = 0, 0
	}
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			continue
		}
		mp := v1alpha1.ModelPod{Name: p.Name, Node: p.Spec.NodeName, Role: roleOf(p), Ready: podReady(p), Draining: draining[p.Name]}
		w := &v1alpha1.GPUWorkload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err == nil {
			mp.Phase = w.Status.Phase
			for _, ct := range w.Status.Containers {
				mp.GPUs = append(mp.GPUs, ct.LeasedGPUs...)
			}
		}
		ns := nodeStatus(m, mp.Node)
		switch {
		case mp.Role == v1alpha1.RoleReplica && mp.Ready:
			m.Status.Replicas++
			if ns != nil {
				ns.Replicas++
			}
		case mp.Role == v1alpha1.RoleStandby && mp.Phase == v1alpha1.PhaseSuspended:
			m.Status.Standbys++
			if ns != nil {
				ns.Standbys++
			}
		}
		m.Status.Pods = append(m.Status.Pods, mp)
	}
	slices.SortFunc(m.Status.Pods, func(a, b v1alpha1.ModelPod) int {
		if a.Name < b.Name {
			return -1
		}
		if a.Name > b.Name {
			return 1
		}
		return 0
	})
	interval := c.StatsInterval
	if interval <= 0 {
		interval = time.Minute
	}
	c.mu.Lock()
	last := c.wrote[key]
	c.mu.Unlock()
	if time.Since(last) >= interval {
		c.Router.WithStats(key, func(s *demand.Stats) {
			s.Tick(time.Now())
			if s.Changed() || m.Status.Stats.UpdateTime == nil {
				m.Status.Stats = s.Export(time.Now())
			}
		})
		c.mu.Lock()
		c.wrote[key] = time.Now()
		c.mu.Unlock()
	}
	var msgs []string
	if names := c.Router.Conflicts(key); len(names) > 0 {
		msgs = append(msgs, fmt.Sprintf("an older model serves %s; requests for it go there", strings.Join(names, ", ")))
	}
	if msg := c.Activator.LastError(key); msg != "" {
		msgs = append(msgs, "starting a replica failed, retrying later: "+msg)
	}
	if m.Status.Phase == v1alpha1.ModelReady {
		m.Status.Message = strings.Join(msgs, "; ")
	}
	if m.Status.Phase == v1alpha1.ModelReady && m.Status.Replicas == 0 && u.Queued > 0 && len(imageNodes(m)) > 0 {
		if c.Activator.NoRoom(client.ObjectKeyFromObject(m)) {
			msgs = append(msgs, "no node of the model has room for a replica now")
			m.Status.Message = strings.Join(msgs, "; ")
		}
	}
	m.Status.ObservedGeneration = m.Generation
}

// writeStatus writes the status if it changed. The lists of the status are
// written whole, so the write fails on a conflict instead of undoing what a
// build or the planner wrote meanwhile.
func (c *Controller) writeStatus(ctx context.Context, orig, m *v1alpha1.Model) error {
	if equality.Semantic.DeepEqual(orig.Status, m.Status) {
		return nil
	}
	return client.IgnoreNotFound(c.Client.Status().Patch(ctx, m, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})))
}
