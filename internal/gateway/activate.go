package gateway

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
)

func (a *Activator) poll() time.Duration {
	if a.Poll > 0 {
		return a.Poll
	}
	return 500 * time.Millisecond
}

// modelPods returns the model and its pods.
func (a *Activator) modelPods(ctx context.Context, key types.NamespacedName) (*v1alpha1.Model, []corev1.Pod, error) {
	m := &v1alpha1.Model{}
	if err := a.Client.Get(ctx, key, m); err != nil {
		return nil, nil, err
	}
	pods := &corev1.PodList{}
	if err := a.Client.List(ctx, pods, client.InNamespace(key.Namespace), client.MatchingLabels{LabelModel: key.Name}); err != nil {
		return nil, nil, err
	}
	return m, pods.Items, nil
}

// activate starts a replica of the model on the node: from a standby if
// there is one, otherwise from the node's image. For the first replica it
// ends idle replicas of other models if their GPUs are needed.
func (a *Activator) activate(ctx context.Context, node string, key types.NamespacedName, first bool) error {
	need, none := a.Router.NeedsReplica(key)
	forced := !need && a.isForced(key)
	if forced {
		need, none = true, a.Router.ReadyReplicas(key) == 0
	}
	if !need || none != first {
		return errNothingToDo
	}
	a.mu.Lock()
	if a.active == nil {
		a.active = map[types.NamespacedName]bool{}
	}
	if a.active[key] {
		a.mu.Unlock()
		return errNothingToDo
	}
	a.active[key] = true
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.active, key)
		a.mu.Unlock()
	}()
	m, pods, err := a.modelPods(ctx, key)
	if err != nil {
		return err
	}
	image, ok := readyOn(m, node)
	if !ok {
		return errNothingToDo // the build comes first; waiting requests are woken by the image
	}
	hash := nodeStatus(m, node).TemplateHash
	starting, replicas, here := 0, 0, 0
	for i := range pods {
		p := &pods[i]
		if podGone(p) || roleOf(p) != v1alpha1.RoleReplica {
			continue
		}
		replicas++
		if p.Spec.NodeName == node {
			here++
		}
		if !podReady(p) {
			starting++
		}
	}
	if starting > 0 || replicas >= int(max(m.Spec.MaxReplicas, 1)) {
		if starting == 0 {
			a.unforce(key)
		}
		return errNothingToDo
	}
	if lim := int(m.Spec.Placement.MaxReplicasPerNode); lim > 0 && here >= lim {
		return errNothingToDo
	}
	a.unforce(key)
	start := time.Now()
	if !forced {
		a.Router.WithStats(key, func(s *demand.Stats) { s.DemandEvent(start, first) })
	}

	count := gpuCount(&m.Spec.Template)
	evicted, err := a.makeRoom(ctx, node, key, int(count), first)
	if err != nil {
		return err
	}

	var standby *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) != v1alpha1.RoleStandby || podGone(p) || p.Spec.NodeName != node || p.Labels[LabelTemplateHash] != hash {
			continue
		}
		w := &v1alpha1.GPUWorkload{}
		if err := a.Client.Get(ctx, client.ObjectKeyFromObject(p), w); err != nil || w.Status.Phase != v1alpha1.PhaseSuspended {
			continue
		}
		standby = p
		break
	}
	source := v1alpha1.SourceStandby
	var pod *corev1.Pod
	cached := false
	if standby != nil {
		pod = standby
		patch := client.MergeFrom(pod.DeepCopy())
		pod.Labels[LabelRole] = string(v1alpha1.RoleReplica)
		if err := retry.OnError(apiBackoff, transient, func() error { return a.Client.Patch(ctx, pod, patch) }); err != nil {
			return fmt.Errorf("making standby %s a replica: %w", pod.Name, err)
		}
		if err := retry.OnError(apiBackoff, transient, func() error {
			return a.setState(ctx, client.ObjectKeyFromObject(pod), v1alpha1.WorkloadRunning)
		}); err != nil {
			return err
		}
	} else {
		source = v1alpha1.SourceImage
		cached = a.imageCached(ctx, node, m.Namespace, image)
		// Ended replicas count against the node's slots until their pods
		// are gone; the kubelet would reject the new pod before.
		if err := a.waitSlots(ctx, node, int64(count)); err != nil {
			return err
		}
		pod = newPod(m, v1alpha1.RoleReplica, hash, image, node)
		if err := retry.OnError(apiBackoff, transient, func() error { return a.Client.Create(ctx, pod) }); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("creating a replica from the image: %w", err)
		}
	}
	a.Log.Info("starting a replica", "model", key.String(), "node", node, "pod", pod.Name, "source", source, "first", first, "evicted", evicted)
	a.markStarting(pod, true)
	defer a.markStarting(pod, false)
	if err := a.waitReady(ctx, client.ObjectKeyFromObject(pod)); err != nil {
		return fmt.Errorf("replica %s: %w", pod.Name, err)
	}
	d := time.Since(start)
	a.Log.Info("replica ready", "model", key.String(), "node", node, "pod", pod.Name, "source", source, "seconds", d.Seconds())
	a.Metrics.ObserveActivation(key.String(), string(source), d)
	a.Router.WithStats(key, func(s *demand.Stats) { s.Activated(node, source, cached, d.Seconds()) })
	if a.OnStarted != nil {
		a.OnStarted(key)
	}
	return a.recordActivation(ctx, key, v1alpha1.ModelActivation{
		Time: metav1.NewTime(start), Node: node, Source: source, Seconds: demand.FormatFloat(d.Seconds()), Evicted: evicted,
	})
}

func (a *Activator) recordActivation(ctx context.Context, key types.NamespacedName, act v1alpha1.ModelActivation) error {
	m := &v1alpha1.Model{}
	if err := a.Client.Get(ctx, key, m); err != nil {
		return client.IgnoreNotFound(err)
	}
	patch := client.MergeFrom(m.DeepCopy())
	m.Status.LastActivation = &act
	return client.IgnoreNotFound(retry.OnError(apiBackoff, transient, func() error { return a.Client.Status().Patch(ctx, m, patch) }))
}

// setState sets the desired state of a pod's GPUWorkload.
func (a *Activator) setState(ctx context.Context, key types.NamespacedName, state v1alpha1.WorkloadState) error {
	w := &v1alpha1.GPUWorkload{}
	if err := a.Client.Get(ctx, key, w); err != nil {
		return fmt.Errorf("reading the GPUWorkload of %s: %w", key.Name, err)
	}
	patch := client.MergeFrom(w.DeepCopy())
	w.Spec.State = state
	return a.Client.Patch(ctx, w, patch)
}

// waitReady waits until the pod is ready, and fails when it ends or its
// GPUWorkload fails.
func (a *Activator) waitReady(ctx context.Context, key types.NamespacedName) error {
	timeout := a.ReadyTimeout
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	seen := false
	for {
		p := &corev1.Pod{}
		if err := a.Client.Get(ctx, key, p); err != nil {
			// A pod just created is not in the cache yet.
			if apierrors.IsNotFound(err) && seen {
				return errPodDeleted
			}
		} else {
			seen = true
			if podReady(p) {
				return nil
			}
			if p.DeletionTimestamp != nil {
				return errPodDeleted
			}
			if podGone(p) {
				return fmt.Errorf("the pod ended: %s", p.Status.Phase)
			}
			w := &v1alpha1.GPUWorkload{}
			if err := a.Client.Get(ctx, key, w); err == nil && w.Status.Phase == v1alpha1.PhaseFailed {
				return fmt.Errorf("its workload failed: %s", w.Status.Message)
			}
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("not ready in time: %w", err)
		}
	}
}

// freeGPUs is the number of pool GPUs of the node that no workload holds.
// The leases come from the GPUWorkloads, which the node agent updates at
// once, and from the GPUNode, which it updates periodically.
func (a *Activator) freeGPUs(ctx context.Context, node string) (int, error) {
	n := &v1alpha1.GPUNode{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return 0, fmt.Errorf("reading the GPUNode %s: %w", node, err)
	}
	leased := map[string]bool{}
	ws := &v1alpha1.GPUWorkloadList{}
	if err := a.Client.List(ctx, ws); err != nil {
		return 0, err
	}
	for _, w := range ws.Items {
		if w.Status.NodeName != node {
			continue
		}
		for _, c := range w.Status.Containers {
			for _, g := range c.LeasedGPUs {
				leased[g] = true
			}
		}
	}
	free := 0
	for _, g := range n.Status.GPUs {
		if g.State == v1alpha1.GPUStateReserved && g.LeasedTo == nil && !leased[g.UUID] {
			free++
		}
	}
	return free, nil
}

// waitLeased waits until the pod's workload holds its GPUs, so that the
// next task of the node sees them taken.
func (a *Activator) waitLeased(ctx context.Context, key types.NamespacedName, count int) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	for {
		w := &v1alpha1.GPUWorkload{}
		if err := a.Client.Get(ctx, key, w); err == nil {
			held := 0
			for _, c := range w.Status.Containers {
				held += len(c.LeasedGPUs)
			}
			if held >= count || w.Status.Phase == v1alpha1.PhaseFailed {
				return nil
			}
		}
		if err := sleepCtx(ctx, a.poll()); err != nil {
			return fmt.Errorf("%s holds no GPUs yet: %w", key.Name, err)
		}
	}
}
