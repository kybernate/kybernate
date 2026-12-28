package gateway

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// imageCached reports whether most of an image is in the page cache of the
// node.
func (a *Activator) imageCached(ctx context.Context, node, namespace, image string) bool {
	n := &v1alpha1.GPUNode{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return false
	}
	for _, img := range n.Status.Images {
		if img.Namespace == namespace && img.Pod == image && img.SizeBytes > 0 {
			return float64(img.CachedBytes) >= 0.9*float64(img.SizeBytes)
		}
	}
	return false
}

// addStandby restores one more standby of the model on the node from the
// node's image, when the plan wants more than there are and none is being
// restored on the node.
func (a *Activator) addStandby(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	image, ok := readyOn(m, node)
	if !ok {
		return errNothingToDo
	}
	have := 0
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleStandby && !podGone(&pods[i]) && pods[i].Spec.NodeName == node {
			have++
		}
	}
	if have >= int(wantStandby(m, node)) {
		return errNothingToDo
	}
	if busy, err := a.restoring(ctx, node); err != nil || busy {
		return errNothingToDo
	}
	if ok, err := a.slotsFree(ctx, node, int64(gpuCount(&m.Spec.Template))); err != nil || !ok {
		if err == nil {
			err = fmt.Errorf("no free %s slot on node %s for a standby", ResourceName, node)
		}
		return err
	}
	pod := newPod(m, v1alpha1.RoleStandby, nodeStatus(m, node).TemplateHash, image, node)
	if err := a.Client.Create(ctx, pod); err != nil {
		return fmt.Errorf("creating a standby: %w", err)
	}
	a.Log.Info("restoring a standby", "model", key.String(), "node", node, "pod", pod.Name)
	// The worker does not wait for the restore: restoring() keeps the next
	// standby of the node back until this one is suspended.
	return nil
}

// restoring reports whether a workload on the node is being read from disk.
func (a *Activator) restoring(ctx context.Context, node string) (bool, error) {
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws); err != nil {
		return false, err
	}
	phases := map[types.NamespacedName]v1alpha1.WorkloadPhase{}
	for _, w := range ws.Items {
		if w.Status.NodeName == node && w.Status.Phase == v1alpha1.PhaseRestoring {
			return true, nil
		}
		phases[client.ObjectKeyFromObject(&w)] = w.Status.Phase
	}
	// A standby just created may not have its GPUWorkload yet.
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.MatchingFields{"spec.nodeName": node}, client.MatchingLabels{LabelRole: string(v1alpha1.RoleStandby)}); err != nil {
		return false, err
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if podGone(p) {
			continue
		}
		switch phases[client.ObjectKeyFromObject(p)] {
		// The node agent moves standbys to disk when the host memory runs
		// short; nothing is read for them until they resume.
		case v1alpha1.PhaseSuspended, v1alpha1.PhaseDisk, v1alpha1.PhaseFailed:
			continue
		}
		// Only pods of the gateway count; anyone can set their labels.
		if m, err := a.modelOf(ctx, p); err != nil || m != nil {
			return m != nil, err
		}
	}
	return false, nil
}
