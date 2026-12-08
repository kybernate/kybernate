package gateway

import (
	"context"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

// resumeStrandedReplicas sets replicas back to Running whose start was cut
// short, for example by a timeout of the API server after the standby had
// become a replica but before it was told to resume.
func (c *Controller) resumeStrandedReplicas(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	for i := range pods {
		p := &pods[i]
		if roleOf(p) != v1alpha1.RoleReplica || podGone(p) || time.Since(p.CreationTimestamp.Time) < time.Minute {
			continue
		}
		w := &v1alpha1.GPUWorkload{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err != nil {
			continue
		}
		if w.Spec.State == v1alpha1.WorkloadSuspended && w.Status.Phase == v1alpha1.PhaseSuspended {
			c.Log.Info("resuming a replica whose start was cut short", "model", m.Namespace+"/"+m.Name, "pod", p.Name)
			patch := client.MergeFrom(w.DeepCopy())
			w.Spec.State = v1alpha1.WorkloadRunning
			_ = c.Client.Patch(ctx, w, patch)
			continue
		}
		// A replica that did not become ready and that no start waits for
		// ends; the next request starts the model again.
		if !podReady(p) && time.Since(p.CreationTimestamp.Time) > stuckReplica && !c.Activator.Starting(p.Namespace, p.Name) {
			c.Log.Info("ending a replica that did not become ready", "model", m.Namespace+"/"+m.Name, "pod", p.Name, "phase", w.Status.Phase)
			_ = c.Client.Delete(ctx, p)
		}
	}
}

// stuckReplica is how long a replica may stay unready without a start
// waiting for it.
var stuckReplica = 5 * time.Minute

// reconcileStandbys asks for more standbys or deletes extra ones, on every
// node.
func (c *Controller) reconcileStandbys(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod) {
	standbys := map[string][]*corev1.Pod{}
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleStandby && !podGone(p) {
			standbys[p.Spec.NodeName] = append(standbys[p.Spec.NodeName], p)
		}
		// Pods that ended are cleaned up after a while, so that their logs
		// can be read.
		if p.DeletionTimestamp == nil && (p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded) &&
			roleOf(p) != v1alpha1.RoleBuild && time.Since(p.CreationTimestamp.Time) > failedPodTTL {
			_ = c.Client.Delete(ctx, p)
		}
	}
	for _, ns := range m.Status.Nodes {
		var have []*corev1.Pod
		for _, p := range standbys[ns.Name] {
			if p.Labels[LabelTemplateHash] == ns.TemplateHash {
				have = append(have, p)
			}
		}
		want := int(wantStandby(m, ns.Name))
		switch {
		case len(have) < want:
			c.Activator.Enqueue(c.ctx, ns.Name, client.ObjectKeyFromObject(m), taskStandby)
		case len(have) > want:
			// The newest go first, but only standbys older than a minute: the
			// cache may still show a standby that just became a replica.
			sort.Slice(have, func(i, j int) bool {
				return have[j].CreationTimestamp.Before(&have[i].CreationTimestamp)
			})
			for _, p := range have[:len(have)-want] {
				if time.Since(p.CreationTimestamp.Time) < time.Minute {
					continue
				}
				c.Log.Info("deleting a standby beyond the plan", "model", m.Namespace+"/"+m.Name, "node", ns.Name, "pod", p.Name)
				_ = c.Client.Delete(ctx, p)
			}
		}
	}
}

// endIdle ends replicas without requests for IdleAfter, or all idle ones
// when now is set, down to MinReplicas. It returns the ended pods.
func (c *Controller) endIdle(ctx context.Context, m *v1alpha1.Model, now bool) []string {
	idle := m.Spec.IdleAfter.Duration
	if idle <= 0 {
		idle = 5 * time.Minute
	}
	u, ok := c.Router.Usage(client.ObjectKeyFromObject(m))
	if !ok || u.Queued > 0 {
		return nil
	}
	serving := 0
	for _, p := range u.Pods {
		if p.Ready && !p.Draining {
			serving++
		}
	}
	// The least recently used go first.
	pods := slices.Clone(u.Pods)
	slices.SortFunc(pods, func(a, b router.Usage) int { return a.LastUsed.Compare(b.LastUsed) })
	var ended []string
	for _, p := range pods {
		if serving <= int(m.Spec.MinReplicas) {
			break
		}
		if !p.Ready || p.Draining || p.Inflight > 0 || (!now && time.Since(p.LastUsed) <= idle) {
			continue
		}
		c.Log.Info("ending an idle replica", "model", m.Namespace+"/"+m.Name, "pod", p.Pod, "idle", time.Since(p.LastUsed).Round(time.Second))
		if err := c.Activator.end(ctx, client.ObjectKeyFromObject(m), p.Pod); err != nil {
			c.Log.Warn("ending an idle replica failed", "pod", p.Pod, "error", err)
			continue
		}
		serving--
		ended = append(ended, p.Pod)
	}
	return ended
}

// keepMinReplicas starts a replica when fewer than MinReplicas run or start.
func (c *Controller) keepMinReplicas(m *v1alpha1.Model, pods []corev1.Pod) {
	want := int(min(m.Spec.MinReplicas, max(m.Spec.MaxReplicas, 1)))
	if want == 0 {
		return
	}
	have, ready := 0, 0
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleReplica && !podGone(p) {
			have++
			if podReady(p) {
				ready++
			}
		}
	}
	if have < want {
		c.Activator.Force(c.ctx, client.ObjectKeyFromObject(m), ready == 0)
	}
}
