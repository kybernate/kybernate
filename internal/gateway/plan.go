package gateway

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
	"github.com/kybernate/kybernate/internal/gateway/router"
	"github.com/kybernate/kybernate/internal/planner"
)

// Planner runs the standby planner for every node with model images, once
// per Interval. A model with images on several nodes is planned on each with
// its share, see planner.Model.Nodes. The planner writes the plan of each
// node into the status of the Model and the cached images into the GPUNode.
type Planner struct {
	Client   client.Client
	Router   *router.Router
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
	// Readiness, if set, estimates how the next replica of a model would
	// start on each of its nodes. The planner writes it into the status
	// every round.
	Readiness func(ctx context.Context, m *v1alpha1.Model) (map[string]v1alpha1.NodeReadiness, error)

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
		if m.DeletionTimestamp != nil {
			continue
		}
		for _, n := range imageNodes(m) {
			byNode[n] = append(byNode[n], m)
		}
	}
	plans := map[types.NamespacedName]map[string]v1alpha1.ModelPlan{}
	for node, models := range byNode {
		if err := p.planNode(ctx, node, models, now, plans); err != nil {
			p.Log.Warn("planning a node failed", "node", node, "error", err)
		}
	}
	for i := range ms.Items {
		m := &ms.Items[i]
		if m.DeletionTimestamp != nil {
			continue
		}
		key := client.ObjectKeyFromObject(m)
		var ready map[string]v1alpha1.NodeReadiness
		if p.Readiness != nil {
			r, err := p.Readiness(ctx, m)
			if err != nil {
				p.Log.Warn("estimating the readiness failed", "model", key.String(), "error", err)
			}
			ready = r
		}
		if err := p.writePlans(ctx, key, plans[key], ready); err != nil {
			p.Log.Warn("writing a plan failed", "model", key.String(), "error", err)
		}
	}
	// Nodes without model images keep nothing in the page cache.
	gns := &v1alpha1.GPUNodeList{}
	if err := p.Client.List(ctx, gns); err != nil {
		return err
	}
	for i := range gns.Items {
		n := &gns.Items[i]
		if _, ok := byNode[n.Name]; ok || len(n.Spec.CachedImages) == 0 {
			continue
		}
		patch := client.MergeFrom(n.DeepCopy())
		n.Spec.CachedImages = nil
		if err := p.Client.Patch(ctx, n, patch); err != nil {
			p.Log.Warn("clearing the cached images failed", "node", n.Name, "error", err)
		}
	}
	return nil
}

// RefreshReadiness writes the readiness of a model at once, for example
// after one of its replicas started.
func (p *Planner) RefreshReadiness(ctx context.Context, key types.NamespacedName) {
	if p.Readiness == nil {
		return
	}
	m := &v1alpha1.Model{}
	if err := p.Client.Get(ctx, key, m); err != nil {
		return
	}
	r, err := p.Readiness(ctx, m)
	if err != nil {
		return
	}
	if err := p.writePlans(ctx, key, nil, r); err != nil {
		p.Log.Debug("writing the readiness failed", "model", key.String(), "error", err)
	}
}

// writePlans writes the changed plans of a model's nodes and their
// readiness, if any.
func (p *Planner) writePlans(ctx context.Context, key types.NamespacedName, plans map[string]v1alpha1.ModelPlan, ready map[string]v1alpha1.NodeReadiness) error {
	if len(plans) == 0 && ready == nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		m := &v1alpha1.Model{}
		if err := p.Client.Get(ctx, key, m); err != nil {
			return client.IgnoreNotFound(err)
		}
		orig := m.DeepCopy()
		for node, pl := range plans {
			if ns := nodeStatus(m, node); ns != nil {
				ns.Plan = pl
			}
		}
		if ready != nil {
			for i := range m.Status.Nodes {
				ns := &m.Status.Nodes[i]
				if r, ok := ready[ns.Name]; ok {
					ns.Readiness = &r
				} else {
					ns.Readiness = nil
				}
			}
		}
		if equality.Semantic.DeepEqual(orig.Status, m.Status) {
			return nil
		}
		if err := p.Client.Status().Patch(ctx, m, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		if p.OnPlan != nil && len(plans) > 0 {
			p.OnPlan(key)
		}
		return nil
	})
}

func (p *Planner) planNode(ctx context.Context, node string, models []*v1alpha1.Model, now time.Time, out map[types.NamespacedName]map[string]v1alpha1.ModelPlan) error {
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
		ns := nodeStatus(m, node)
		nodes := imageNodes(m)
		rank := slices.Index(nodes, node)
		img := images[types.NamespacedName{Namespace: m.Namespace, Name: ns.Image}]
		pm := planner.Model{
			Name:       key.String(),
			Priority:   float64(m.Spec.Priority),
			MinStandby: int(share(m.Spec.MinStandby, rank, len(nodes))),
			MaxStandby: int(share(max(m.Spec.MaxStandby, m.Spec.MinStandby), rank, len(nodes))),
			HasImage:   img.SizeBytes > 0,
			Nodes:      len(nodes),
			Rank:       rank,
			Current:    planner.Plan{Standby: int(ns.Plan.Standby), Cache: ns.Plan.CacheImage, Reason: ns.Plan.Reason},
		}
		if ns.Plan.Time != nil {
			pm.Since = ns.Plan.Time.Time
		}
		pm.StandbyBytes, pm.ImageBytes = img.SizeBytes, img.SizeBytes
		ours += int64(ns.Standbys) * img.SizeBytes
		p.Router.WithStats(key, func(s *demand.Stats) {
			pm.DemandRate = s.Expected(now)
			pm.RampUp, pm.RampRequests = s.RampUp()
			pm.StandbySeconds, pm.CachedSeconds, pm.DiskSeconds, _ = s.TimesOn(node)
			if img.SizeBytes > 0 {
				s.SetStandbyBytes(img.SizeBytes)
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
		ns := nodeStatus(m, node)
		if pl.Cache {
			cached = append(cached, v1alpha1.ImageReference{Namespace: m.Namespace, Pod: ns.Image})
		}
		next := v1alpha1.ModelPlan{Standby: int32(pl.Standby), CacheImage: pl.Cache, Reason: pl.Reason, Time: ns.Plan.Time}
		if next.Standby != ns.Plan.Standby || next.CacheImage != ns.Plan.CacheImage || next.Time == nil {
			next.Time = &metav1.Time{Time: now}
		}
		if equality.Semantic.DeepEqual(next, ns.Plan) {
			continue
		}
		key := client.ObjectKeyFromObject(m)
		if out[key] == nil {
			out[key] = map[string]v1alpha1.ModelPlan{}
		}
		out[key][node] = next
		p.Log.Info("plan", "model", key.String(), "node", node, "standby", next.Standby, "cacheImage", next.CacheImage, "reason", next.Reason)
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
