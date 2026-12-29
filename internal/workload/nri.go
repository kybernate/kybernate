package workload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/nri/pkg/api"
	"github.com/containerd/nri/pkg/stub"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// DefaultNRISocket is containerd's NRI socket.
const DefaultNRISocket = "/var/run/nri/nri.sock"

// RunNRI connects the manager to containerd as the NRI plugin "kybernate"
// and reconnects when the connection ends, for example when containerd
// restarts.
func (m *Manager) RunNRI(ctx context.Context, socket string) error {
	m.init()
	for ctx.Err() == nil {
		closed := make(chan struct{})
		s, err := stub.New(m,
			stub.WithPluginName("kybernate"),
			stub.WithPluginIdx("10"),
			stub.WithSocketPath(socket),
			stub.WithOnClose(func() { close(closed) }),
		)
		if err != nil {
			return fmt.Errorf("creating the NRI plugin: %w", err)
		}
		if err := s.Start(ctx); err != nil {
			m.setNRI(false, fmt.Sprintf("connecting to containerd's NRI socket %s failed: %v; NRI must be enabled in containerd", socket, err))
			m.Log.Warn("connecting to containerd's NRI socket failed, retrying", "socket", socket, "error", err)
			sleep(ctx, 5*time.Second)
			continue
		}
		m.setNRI(true, "")
		m.Log.Info("NRI plugin registered with containerd", "socket", socket)
		select {
		case <-ctx.Done():
			s.Stop()
		case <-closed:
			m.setNRI(false, "the NRI connection to containerd closed, reconnecting")
			m.Log.Warn("the NRI connection closed, reconnecting")
			s.Stop()
			sleep(ctx, time.Second)
		}
	}
	return nil
}

// nriState is whether the NRI plugin is registered with containerd, and why
// not.
type nriState struct {
	connected bool
	problem   string
}

func (m *Manager) setNRI(connected bool, problem string) {
	m.nri.Store(&nriState{connected: connected, problem: problem})
}

// NRIState reports whether the NRI plugin is registered with containerd and,
// if not, why. Before the first attempt it reports a pending connection.
func (m *Manager) NRIState() (bool, string) {
	st := m.nri.Load()
	if st == nil {
		return false, "the NRI plugin has not connected to containerd yet"
	}
	return st.connected, st.problem
}

// Synchronize learns which containers run when the plugin (re)connects. A
// container the manager knows keeps its state: a change of it may be under
// way right now. The others ran before the agent started; their annotations
// tell which GPUs they see, and recoverPod finds out which they hold.
//
// containerd waits only seconds for the answer, so nothing here asks the API
// server or the driver.
func (m *Manager) Synchronize(ctx context.Context, sandboxes []*api.PodSandbox, containers []*api.Container) ([]*api.ContainerUpdate, error) {
	m.init()
	pods := make(map[string]*api.PodSandbox, len(sandboxes))
	for _, sb := range sandboxes {
		pods[sb.GetId()] = sb
	}
	listed := map[string]bool{}
	for _, ctr := range containers {
		if !running(ctr) {
			continue
		}
		listed[ctr.GetId()] = true
		m.mu.Lock()
		_, known := m.containers[ctr.GetId()]
		m.mu.Unlock()
		if known {
			continue
		}
		ann := ctr.GetAnnotations()
		visible := splitList(ann[AnnotationVisibleGPUs])
		sb := pods[ctr.GetPodSandboxId()]
		if len(visible) == 0 {
			m.detectMissedContainer(ctx, sb, ctr)
			continue
		}
		if sb == nil {
			m.Log.Warn("cannot tell the pod of a container with GPUs", "container", ctr.GetName(), "id", ctr.GetId())
			sb = &api.PodSandbox{}
		}
		c := &container{
			Pod:  podKey{Namespace: sb.GetNamespace(), Name: sb.GetName(), UID: types.UID(sb.GetUid())},
			Name: ctr.GetName(), ID: ctr.GetId(),
			Count: parseCount(ann[AnnotationGPUCount]), Visible: visible, Physical: slices.Clone(visible),
			Isolation: v1alpha1.IsolationStrict, Shim: sb.GetRuntimeHandler() == m.shimHandler(),
			Job: ann[AnnotationLaunchedAsJob] == "true", Unverified: true,
		}
		if len(visible) > c.Count || sb.GetAnnotations()[AnnotationIsolation] == string(v1alpha1.IsolationMigratable) {
			c.Isolation = v1alpha1.IsolationMigratable
		}
		if devices := splitList(ann[AnnotationDeviceGPUs]); len(devices) > 0 {
			c.Devices, c.Isolation = devices, v1alpha1.IsolationMigratable
		}
		m.mu.Lock()
		m.containers[c.ID] = c
		m.mu.Unlock()
		m.Log.Info("found a container with GPUs", "pod", c.Pod.String(), "container", c.Name, "id", c.ID)
	}
	// Containers that ended while the connection was down.
	m.mu.Lock()
	var missing []string
	for id := range m.containers {
		if !listed[id] {
			missing = append(missing, id)
		}
	}
	m.synced = true
	m.mu.Unlock()
	for _, id := range missing {
		if pids, err := m.Procs.ContainerPIDs(id); err == nil && len(pids) == 0 {
			m.forget(id, "ended while containerd was not connected")
		}
	}
	m.Kick()
	return nil, nil
}

// detectMissedContainer finds containers of Kybernate pods that requested
// GPUs but were created while the node agent was not connected to
// containerd, so they got no GPU. Only a new container can get one: the
// workload is marked Failed with a hint to delete the pod.
func (m *Manager) detectMissedContainer(ctx context.Context, sb *api.PodSandbox, ctr *api.Container) {
	if sb == nil {
		return
	}
	// Synchronize lists every container of the node and must answer within
	// seconds: no API call here, only the environment or the pod cache.
	pod, count, isolation, err := m.requestOf(sb, ctr)
	if err != nil {
		return
	}
	if pod == nil {
		if m.Pods == nil {
			return
		}
		pod = &corev1.Pod{}
		if err := m.Pods.Get(ctx, types.NamespacedName{Namespace: sb.GetNamespace(), Name: sb.GetName()}, pod); err != nil || pod.UID != types.UID(sb.GetUid()) {
			return
		}
		if count, isolation, err = m.gpuRequest(pod, ctr.GetName()); err != nil {
			return
		}
	}
	if count == 0 {
		return
	}
	key := keyOf(pod)
	m.mu.Lock()
	m.containers[ctr.GetId()] = &container{Pod: key, Name: ctr.GetName(), ID: ctr.GetId(), Isolation: isolation, Count: count}
	m.phases[key] = v1alpha1.PhaseFailed
	m.messages[key] = "the container was created while the node agent was not running and has no GPU; delete the pod to get GPUs"
	m.mu.Unlock()
	m.Log.Error("a Kybernate container started without GPUs while the node agent was down", "pod", key.Namespace+"/"+key.Name, "container", ctr.GetName())
}

func running(ctr *api.Container) bool {
	switch ctr.GetState() {
	case api.ContainerState_CONTAINER_RUNNING, api.ContainerState_CONTAINER_CREATED:
		return true
	}
	return false
}

// CreateContainer leases GPUs to containers of Kybernate pods and injects
// them as CDI devices.
func (m *Manager) CreateContainer(ctx context.Context, sandbox *api.PodSandbox, ctr *api.Container) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	m.init()
	start := m.now()
	defer m.slow("create", sandbox, ctr, start)
	// The device plugin tells the container how many GPUs it requested; with
	// the pod's annotations from the sandbox, the handler needs no API call.
	pod, count, isolation, err := m.requestOf(sandbox, ctr)
	if err != nil {
		return nil, nil, fmt.Errorf("kybernate: %w", err)
	}
	if pod == nil {
		// Static pods, such as the API server and etcd of RKE2 or kubeadm,
		// get no GPUs from the pool. Asking the API server about them could
		// keep the API server itself from starting.
		if staticPod(sandbox) {
			return nil, nil, nil
		}
		pod, err = m.getPod(ctx, sandbox.GetNamespace(), sandbox.GetName(), types.UID(sandbox.GetUid()))
		if d := m.now().Sub(start); d > slowNRI {
			m.Log.Warn("reading the pod for NRI was slow", "pod", sandbox.GetNamespace()+"/"+sandbox.GetName(), "seconds", d.Seconds())
		}
		if err != nil {
			if apierrors.IsNotFound(err) {
				return nil, nil, nil
			}
			// Containers that requested pool GPUs carry the count from the
			// device plugin, so this one most likely needs none. Refusing it
			// while the API server is away could block the control plane.
			m.Log.Warn("cannot read the pod of a container without a GPU count, starting it without GPUs",
				"pod", sandbox.GetNamespace()+"/"+sandbox.GetName(), "container", ctr.GetName(), "error", err)
			return nil, nil, nil
		}
		count, isolation, err = m.gpuRequest(pod, ctr.GetName())
		if err != nil {
			return nil, nil, fmt.Errorf("kybernate: %w", err)
		}
	}
	if count == 0 {
		return nil, nil, nil
	}
	key := keyOf(pod)
	c := &container{Pod: key, Name: ctr.GetName(), ID: ctr.GetId(), Isolation: isolation, Count: count,
		Shim: sandbox.GetRuntimeHandler() == m.shimHandler()}
	restoreAdj := &api.ContainerAdjustment{}
	restored, err := m.migrateFrom(ctx, pod, c, restoreAdj)
	if !restored {
		restored, err = m.restoreFrom(ctx, pod, c, restoreAdj)
	}
	if restored {
		if err != nil {
			m.Log.Warn("cannot restore a container from its image", "pod", key.Namespace+"/"+key.Name, "container", c.Name, "error", err)
			return nil, nil, fmt.Errorf("kybernate: %w", err)
		}
		m.mu.Lock()
		m.containers[c.ID] = c
		m.phases[key] = v1alpha1.PhaseRestoring
		m.images[key] = pod.Annotations[AnnotationRestoreFrom]
		if mg, ok := m.migrated[key]; ok {
			m.images[key] = mg.image
		}
		m.suspended[key] = m.now()
		if pod.Annotations[AnnotationStandby] == "true" {
			m.initial[key] = v1alpha1.WorkloadSuspended
		}
		delete(m.messages, key)
		m.mu.Unlock()
		m.Log.Info("container restores from an image", "pod", key.Namespace+"/"+key.Name, "container", c.Name,
			"image", pod.Annotations[AnnotationRestoreFrom], "standby", pod.Annotations[AnnotationStandby] == "true", "devices", len(c.Devices))
		m.Kick()
		return restoreAdj, nil, nil
	}
	if err := m.lease(c); err != nil {
		m.Log.Warn("no GPUs for a new container, the kubelet retries", "pod", key.Namespace+"/"+key.Name, "container", c.Name, "error", err)
		return nil, nil, fmt.Errorf("kybernate: %w", err)
	}

	adj := &api.ContainerAdjustment{}
	for _, g := range c.Visible {
		adj.AddCDIDevice(&api.CDIDevice{Name: m.cdiKind() + "=" + g})
	}
	adj.AddEnv("CUDA_VISIBLE_DEVICES", visibleDevices(c))
	// Without the NVIDIA runtime the variable has no effect. With it, "void"
	// keeps images that set it to "all" from seeing further GPUs.
	adj.AddEnv("NVIDIA_VISIBLE_DEVICES", "void")
	adj.AddAnnotation(AnnotationVisibleGPUs, strings.Join(c.Visible, ","))
	adj.AddAnnotation(AnnotationGPUCount, strconv.Itoa(c.Count))
	job := m.launchJob(pod, c, ctr, adj)
	c.Job = job

	m.mu.Lock()
	m.containers[c.ID] = c
	m.phases[key] = v1alpha1.PhaseRunning
	delete(m.messages, key)
	m.mu.Unlock()
	m.Log.Info("GPUs leased", "pod", key.Namespace+"/"+key.Name, "container", c.Name, "gpus", c.Leased, "isolation", c.Isolation, "visible", len(c.Visible), "launchJob", job)
	m.Kick()
	return adj, nil, nil
}

// StopContainer frees the GPUs of a stopped container and forgets it. A
// stopped container never runs again: when the kubelet restarts it, it
// creates a new container with the same name, and the kubelet keeps the
// stopped one around for its logs.
func (m *Manager) StopContainer(_ context.Context, sandbox *api.PodSandbox, ctr *api.Container) ([]*api.ContainerUpdate, error) {
	defer m.slow("stop", sandbox, ctr, m.now())
	m.forget(ctr.GetId(), "stopped")
	return nil, nil
}

// RemoveContainer forgets a removed container.
func (m *Manager) RemoveContainer(_ context.Context, sandbox *api.PodSandbox, ctr *api.Container) error {
	defer m.slow("remove", sandbox, ctr, m.now())
	m.forget(ctr.GetId(), "removed")
	return nil
}

func (m *Manager) forget(id, why string) {
	m.release(id, why)
	m.mu.Lock()
	c := m.containers[id]
	delete(m.containers, id)
	m.mu.Unlock()
	if c != nil {
		m.deleteImage(c)
	}
	m.Kick()
}

func (m *Manager) release(id, why string) {
	m.init()
	gpus := m.Leases.Release(id)
	m.mu.Lock()
	if c, ok := m.containers[id]; ok {
		c.Leased = nil
		if len(gpus) > 0 {
			m.Log.Info("lease released", "pod", c.Pod.Namespace+"/"+c.Pod.Name, "container", c.Name, "gpus", gpus, "reason", why)
		}
	}
	m.mu.Unlock()
	if len(gpus) > 0 {
		m.Kick()
	}
}

func (m *Manager) getPod(ctx context.Context, namespace, name string, uid types.UID) (*corev1.Pod, error) {
	pod := &corev1.Pod{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	cached := false
	if m.Pods != nil {
		if err := m.Pods.Get(ctx, key, pod); err == nil && (uid == "" || pod.UID == uid) {
			cached = true
		}
	}
	if !cached {
		if err := m.Client.Get(ctx, key, pod); err != nil {
			return nil, err
		}
	}
	if uid != "" && pod.UID != uid {
		return nil, apierrors.NewNotFound(corev1.Resource("pods"), name)
	}
	return pod, nil
}

func splitList(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

// errUnverified refuses new leases right after the start of the agent.
var errUnverified = errors.New("the node agent is still checking which GPUs are in use after its start; the kubelet tries again")

var errNoProcess = errors.New("no CUDA process to suspend yet; the workload must have initialized CUDA")

// slowNRI is the duration of an NRI handler worth a warning: containerd
// closes the connection of a plugin that takes two seconds.
const slowNRI = 500 * time.Millisecond

func (m *Manager) slow(what string, sandbox *api.PodSandbox, ctr *api.Container, start time.Time) {
	if d := m.now().Sub(start); d > slowNRI {
		m.Log.Warn("an NRI handler was slow", "handler", what, "pod", sandbox.GetNamespace()+"/"+sandbox.GetName(), "container", ctr.GetName(), "seconds", d.Seconds())
	}
}

// requestOf reads the GPU request of a container from the annotation the
// device plugin set, and returns the pod as far as the sandbox describes it:
// name, UID and annotations. It returns no pod for containers without that
// annotation, which were created before the device plugin set it.
func (m *Manager) requestOf(sandbox *api.PodSandbox, ctr *api.Container) (*corev1.Pod, int, v1alpha1.Isolation, error) {
	if v, ok := ctr.GetAnnotations()[AnnotationGPUCount]; ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, 0, "", fmt.Errorf("invalid %s %q", AnnotationGPUCount, v)
		}
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: sandbox.GetNamespace(), Name: sandbox.GetName(), UID: types.UID(sandbox.GetUid()),
			Annotations: sandbox.GetAnnotations(),
		}}
		isolation := v1alpha1.Isolation(pod.Annotations[AnnotationIsolation])
		switch isolation {
		case "":
			isolation = v1alpha1.IsolationStrict
		case v1alpha1.IsolationStrict, v1alpha1.IsolationMigratable:
		default:
			return nil, 0, "", fmt.Errorf("unknown isolation %q in the annotation %s, use strict or migratable", isolation, AnnotationIsolation)
		}
		return pod, n, isolation, nil
	}
	return nil, 0, "", nil
}

// staticPod reports a pod the kubelet runs from a file, a static pod.
func staticPod(sandbox *api.PodSandbox) bool {
	return sandbox.GetAnnotations()["kubernetes.io/config.source"] == "file"
}

// visibleDevices is CUDA_VISIBLE_DEVICES of a container. A strict container
// sees only its own GPUs, so ordinals name them: an image of it then holds
// no UUID of this node and continues on GPUs of another node. A migratable
// container sees the whole pool, its leased GPUs first, which only UUIDs
// can express.
func visibleDevices(c *container) string {
	if c.Isolation != v1alpha1.IsolationStrict {
		return strings.Join(c.Visible, ",")
	}
	ords := make([]string, len(c.Visible))
	for i := range c.Visible {
		ords[i] = strconv.Itoa(i)
	}
	return strings.Join(ords, ",")
}
