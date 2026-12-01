package gateway

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/planner"
)

// Planner runs the standby planner for every node with models, once per
// Interval. It writes the plan into the status of each Model and the cached
// images into the GPUNode.
type Planner struct {
	Client   client.Client
	Router   *Router
	Log      *slog.Logger
	Settings planner.Settings
	// Interval between planning rounds, one minute by default.
	Interval time.Duration
	// DefaultBudget is the host memory for standbys and cached images on
	// nodes whose agent reports no RAM budget.
	DefaultBudget int64
	// DefaultBudgetPercent, if above 0, sets that budget instead to this
	// share of each node's host memory.
	DefaultBudgetPercent float64
	// OnPlan is called for models whose plan changed.
	OnPlan func(key types.NamespacedName)

	lastChange map[string]time.Time
}

// Start implements manager.Runnable.
func (p *Planner) Start(ctx context.Context) error {
	interval := p.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	p.lastChange = map[string]time.Time{}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.Round(ctx, time.Now()); err != nil && ctx.Err() == nil {
			p.Log.Warn("planning failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// NeedLeaderElection implements manager.LeaderElectionRunnable.
func (p *Planner) NeedLeaderElection() bool { return true }

// Round plans every node once.
func (p *Planner) Round(ctx context.Context, now time.Time) error {
	if p.lastChange == nil {
		p.lastChange = map[string]time.Time{}
	}
	ms := &v1alpha1.ModelList{}
	if err := p.Client.List(ctx, ms); err != nil {
		return err
	}
	byNode := map[string][]*v1alpha1.Model{}
	for i := range ms.Items {
		m := &ms.Items[i]
		if m.DeletionTimestamp == nil && m.Spec.NodeName != "" {
			byNode[m.Spec.NodeName] = append(byNode[m.Spec.NodeName], m)
		}
	}
	for node, models := range byNode {
		if err := p.planNode(ctx, node, models, now); err != nil {
			p.Log.Warn("planning a node failed", "node", node, "error", err)
		}
	}
	return nil
}

func (p *Planner) planNode(ctx context.Context, node string, models []*v1alpha1.Model, now time.Time) error {
	n := &v1alpha1.GPUNode{}
	if err := p.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return err
	}
	images := map[types.NamespacedName]v1alpha1.DiskImage{}
	for _, img := range n.Status.Images {
		images[types.NamespacedName{Namespace: img.Namespace, Name: img.Pod}] = img
	}
	slices.SortFunc(models, func(a, b *v1alpha1.Model) int {
		return compareKeys(client.ObjectKeyFromObject(a), client.ObjectKeyFromObject(b))
	})
	in := planner.Input{Now: now, LastChange: p.lastChange[node]}
	var ours int64
	for _, m := range models {
		key := client.ObjectKeyFromObject(m)
		img := images[types.NamespacedName{Namespace: m.Namespace, Name: m.Status.Image}]
		pm := planner.Model{
			Name:       key.String(),
			Priority:   float64(m.Spec.Priority),
			MinStandby: int(m.Spec.MinStandby),
			MaxStandby: int(max(m.Spec.MaxStandby, m.Spec.MinStandby)),
			HasImage:   m.Status.Phase == v1alpha1.ModelReady && m.Status.Image != "" && img.SizeBytes > 0,
			Current:    planner.Plan{Standby: int(m.Status.Plan.Standby), Cache: m.Status.Plan.CacheImage, Reason: m.Status.Plan.Reason},
		}
		if m.Status.Plan.Time != nil {
			pm.Since = m.Status.Plan.Time.Time
		}
		pm.StandbyBytes, pm.ImageBytes = img.SizeBytes, img.SizeBytes
		ours += int64(m.Status.Standbys) * img.SizeBytes
		p.Router.withStats(key, func(s *stats) {
			pm.DemandRate = s.expected(now)
			for _, c := range s.rampUp {
				pm.RampUp = append(pm.RampUp, int(c))
			}
			pm.RampRequests = s.rampRequests
			pm.StandbySeconds, pm.CachedSeconds, pm.DiskSeconds = s.times()
			if img.SizeBytes > 0 {
				s.standbyBytes = img.SizeBytes
			}
		})
		in.Models = append(in.Models, pm)
	}
	in.Budget = p.budget(n.Status.Tiers, ours)
	plans, changed := planner.Decide(in, p.Settings)
	if changed {
		p.lastChange[node] = now
	}
	var cached []v1alpha1.ImageReference
	for i, m := range models {
		pl := plans[i]
		if pl.Cache && m.Status.Image != "" {
			cached = append(cached, v1alpha1.ImageReference{Namespace: m.Namespace, Pod: m.Status.Image})
		}
		next := v1alpha1.ModelPlan{Standby: int32(pl.Standby), CacheImage: pl.Cache, Reason: pl.Reason, Time: m.Status.Plan.Time}
		if next.Standby != m.Status.Plan.Standby || next.CacheImage != m.Status.Plan.CacheImage || next.Time == nil {
			next.Time = &metav1.Time{Time: now}
		}
		if equality.Semantic.DeepEqual(next, m.Status.Plan) {
			continue
		}
		patch := client.MergeFrom(m.DeepCopy())
		m.Status.Plan = next
		if err := p.Client.Status().Patch(ctx, m, patch); err != nil {
			return err
		}
		p.Log.Info("plan", "model", m.Namespace+"/"+m.Name, "standby", next.Standby, "cacheImage", next.CacheImage, "reason", next.Reason)
		if p.OnPlan != nil {
			p.OnPlan(client.ObjectKeyFromObject(m))
		}
	}
	slices.SortFunc(cached, func(a, b v1alpha1.ImageReference) int {
		return compareKeys(types.NamespacedName{Namespace: a.Namespace, Name: a.Pod}, types.NamespacedName{Namespace: b.Namespace, Name: b.Pod})
	})
	if (len(cached) != 0 || len(n.Spec.CachedImages) != 0) && !equality.Semantic.DeepEqual(cached, n.Spec.CachedImages) {
		patch := client.MergeFrom(n.DeepCopy())
		n.Spec.CachedImages = cached
		if err := p.Client.Patch(ctx, n, patch); err != nil {
			return err
		}
	}
	return nil
}

func compareKeys(a, b types.NamespacedName) int {
	if a.Namespace != b.Namespace {
		if a.Namespace < b.Namespace {
			return -1
		}
		return 1
	}
	if a.Name < b.Name {
		return -1
	}
	if a.Name > b.Name {
		return 1
	}
	return 0
}

// budget is the host memory of a node for standbys and cached images. ours
// is the host memory the node's standbys use now.
func (p *Planner) budget(t *v1alpha1.TierUsage, ours int64) int64 {
	budget := p.DefaultBudget
	if p.DefaultBudgetPercent > 0 {
		budget = 0
		if t != nil {
			budget = int64(float64(t.RAMTotalBytes) * p.DefaultBudgetPercent / 100)
		}
	}
	if t != nil && t.RAMBudgetBytes > 0 {
		// The budget of the agent covers every suspended workload; others
		// than our standbys keep their share.
		others := max(t.RAMUsedBytes-ours, 0)
		budget = t.RAMBudgetBytes - others
	}
	return max(budget, 0)
}
