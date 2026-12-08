package gateway

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// waitSlots waits until the node can admit a pod requesting n of
// Kybernate's GPU resource.
func (a *Activator) waitSlots(ctx context.Context, node string, n int64) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		ok, err := a.slotsFree(ctx, node, n)
		if err == nil && ok {
			return nil
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("no free %s slots on node %s for a new pod: %w", ResourceName, node, err)
		}
	}
}

// slotsFree reports whether the node can admit a pod requesting n of
// Kybernate's GPU resource.
func (a *Activator) slotsFree(ctx context.Context, node string, n int64) (bool, error) {
	nd := &corev1.Node{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, nd); err != nil {
		return false, err
	}
	q, ok := nd.Status.Allocatable[ResourceName]
	if !ok {
		return false, nil
	}
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.MatchingFields{"spec.nodeName": node}); err != nil {
		return false, err
	}
	// The kubelet counts a pod until it has ended, also while it is being
	// deleted.
	used := int64(0)
	for i := range pods.Items {
		if ph := pods.Items[i].Status.Phase; ph != corev1.PodFailed && ph != corev1.PodSucceeded {
			used += podRequests(&pods.Items[i])
		}
	}
	return q.Value()-used >= n, nil
}

// freeForBuild makes room for the build pod of the model on the node and
// creates it, unless MaxBuilds builds run already.
func (a *Activator) freeForBuild(ctx context.Context, node string, key types.NamespacedName) error {
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return client.IgnoreNotFound(err)
	}
	hash := templateHash(m)
	if ns := nodeStatus(m, node); ns != nil && ns.Image != "" && ns.TemplateHash == hash {
		return errNothingToDo
	}
	for i := range pods {
		if roleOf(&pods[i]) == v1alpha1.RoleBuild && pods[i].Spec.NodeName == node && pods[i].Labels[LabelTemplateHash] == hash && !podGone(&pods[i]) {
			return errNothingToDo
		}
	}
	if a.MaxBuilds > 0 {
		builds := &corev1.PodList{}
		if err := a.Client.List(ctx, builds, client.MatchingLabels{LabelRole: string(v1alpha1.RoleBuild)}); err != nil {
			return err
		}
		running := 0
		for i := range builds.Items {
			if !podGone(&builds.Items[i]) {
				running++
			}
		}
		if running >= a.MaxBuilds {
			// The controller asks again.
			return errNothingToDo
		}
	}
	if _, err := a.makeRoom(ctx, node, key, int(gpuCount(&m.Spec.Template)), true); err != nil {
		return err
	}
	if err := a.waitSlots(ctx, node, int64(gpuCount(&m.Spec.Template))); err != nil {
		return err
	}
	pod := newPod(m, v1alpha1.RoleBuild, hash, "", node)
	if err := a.Client.Create(ctx, pod); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating the build pod: %w", err)
	}
	a.Log.Info("building the image", "model", key.String(), "node", node, "pod", pod.Name)
	return a.waitLeased(ctx, client.ObjectKeyFromObject(pod), int(gpuCount(&m.Spec.Template)))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *Activator) isFetching(key types.NamespacedName, node string) bool {
	return a.Fetching != nil && a.Fetching(key, node)
}
