package gateway

import (
	"context"
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
	"github.com/kybernate/kybernate/internal/scheduler"
)

// place collects what the scheduler needs to know about the nodes of the
// model and returns its choices.
func (a *Activator) place(ctx context.Context, key types.NamespacedName, kind taskKind) ([]scheduler.Choice, error) {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return nil, err
	}
	in, _, err := a.schedulerInput(ctx, m, pods, kind)
	if err != nil {
		return nil, err
	}
	return scheduler.Place(in), nil
}

// schedulerInput collects what the scheduler needs to know about the nodes
// of the model, and the replicas of other models that would end on each.
func (a *Activator) schedulerInput(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod, kind taskKind) (scheduler.Input, map[string][]string, error) {
	key := client.ObjectKeyFromObject(m)
	nodes, err := placement(ctx, a.Client, m)
	if err != nil {
		return scheduler.Input{}, nil, err
	}
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws, client.InNamespace(m.Namespace)); err != nil {
		return scheduler.Input{}, nil, err
	}
	suspended := map[string]bool{}
	for _, w := range ws.Items {
		suspended[w.Name] = w.Status.Phase == v1alpha1.PhaseSuspended
	}
	hash := templateHash(m)
	building := map[string]bool{}
	replicas := map[string]int{}
	standby := map[string]bool{}
	for i := range pods {
		p := &pods[i]
		if podGone(p) {
			continue
		}
		switch roleOf(p) {
		case v1alpha1.RoleBuild:
			building[p.Spec.NodeName] = p.Labels[LabelTemplateHash] == hash || building[p.Spec.NodeName]
		case v1alpha1.RoleReplica:
			replicas[p.Spec.NodeName]++
		case v1alpha1.RoleStandby:
			if ns := nodeStatus(m, p.Spec.NodeName); ns != nil && p.Labels[LabelTemplateHash] == ns.TemplateHash && suspended[p.Name] {
				standby[p.Spec.NodeName] = true
			}
		}
	}
	count := int(gpuCount(&m.Spec.Template))
	first := kind == taskFirst
	in := scheduler.Input{GPUs: count, AllowBuild: m.Spec.Placement.Images != v1alpha1.ImagesEverywhere && len(building) == 0}
	a.Router.WithStats(key, func(s *demand.Stats) {
		in.Times.Standby, in.Times.Cache, in.Times.Disk = s.Times()
		in.Times.Build, in.Times.Fetch = s.Build, s.Fetch
	})
	evict := map[string][]string{}
	for _, n := range nodes {
		sn := scheduler.Node{Name: n.Name, Unavailable: n.Unavailable}
		a.Router.WithStats(key, func(s *demand.Stats) {
			sn.Times.Standby, sn.Times.Cache, sn.Times.Disk, sn.Times.Build = s.TimesOn(n.Name)
		})
		if n.Unavailable != "" {
			in.Nodes = append(in.Nodes, sn)
			continue
		}
		img, ready := readyOn(m, n.Name)
		free, err := a.freeGPUs(ctx, n.Name)
		if err != nil {
			sn.Unavailable = err.Error()
			in.Nodes = append(in.Nodes, sn)
			continue
		}
		sn.Ready, sn.Building, sn.Standby = ready, building[n.Name] || a.isFetching(key, n.Name), standby[n.Name]
		if !ready && a.Fetchable != nil {
			sn.Fetchable = a.Fetchable(ctx, m, n.Name)
		}
		sn.Queued, sn.FreeGPUs = a.queued(n.Name), free
		sn.Replicas, sn.MaxReplicas = replicas[n.Name], int(m.Spec.Placement.MaxReplicasPerNode)
		sn.BackingOff = a.backingOff(taskKey{key, kind, n.Name})
		if ready && !sn.Standby {
			sn.Cached = a.imageCached(ctx, n.Name, m.Namespace, img)
		}
		if free < count {
			vs, err := a.victims(ctx, n.Name, key, first)
			if err == nil {
				got := free
				for _, v := range vs {
					if got >= count {
						break
					}
					got += v.gpus
					sn.FreeableGPUs += v.gpus
					sn.EvictSeconds += evictSeconds(v)
					evict[n.Name] = append(evict[n.Name], v.model.Namespace+"/"+v.pod)
				}
			}
		}
		in.Nodes = append(in.Nodes, sn)
	}
	return in, evict, nil
}

// Readiness estimates for every node of the model how its next replica
// would start there now. It is what the scheduler would see for a first
// replica.
func (a *Activator) Readiness(ctx context.Context, m *v1alpha1.Model) (map[string]v1alpha1.NodeReadiness, error) {
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.InNamespace(m.Namespace), client.MatchingLabels{LabelModel: m.Name}); err != nil {
		return nil, err
	}
	in, evict, err := a.schedulerInput(ctx, m, pods.Items, taskFirst)
	if err != nil {
		return nil, err
	}
	free := map[string]int{}
	for _, n := range in.Nodes {
		free[n.Name] = n.FreeGPUs
	}
	out := map[string]v1alpha1.NodeReadiness{}
	for _, e := range scheduler.Evaluate(in) {
		r := v1alpha1.NodeReadiness{Source: v1alpha1.ReadinessSource(e.Action), FreeGPUs: int32(free[e.Node]), Reason: e.Reason}
		if e.Seconds > 0 && (e.Startable || e.Action == scheduler.Build || e.Action == scheduler.Fetch) {
			r.Seconds = strconv.FormatFloat(e.Seconds, 'f', 1, 64)
		}
		if e.Evict {
			r.Evict = evict[e.Node]
		}
		out[e.Node] = r
	}
	return out, nil
}

// evictSeconds is the cost of ending a replica for another model: a few
// seconds for an idle one, more for one that must finish its requests.
func evictSeconds(v victim) float64 {
	if v.inflight > 0 {
		return 30
	}
	return 3
}
