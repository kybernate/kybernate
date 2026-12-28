// Package workload runs the GPU workloads of the Kybernate pool on one node.
//
// Pods with the RuntimeClass kybernate request GPUs as kybernate.io/gpu. The
// node agent serves an NRI plugin to containerd: when such a container is
// created, it leases GPUs from the pool and injects them as CDI devices. For
// every such pod it keeps a GPUWorkload, whose spec.state suspends or resumes
// the pod: suspending moves the GPU memory of its CUDA processes into host
// memory and frees the GPUs, resuming leases GPUs again and restores the
// memory, with the isolation migratable also onto other GPUs of the pool.
package workload

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/lease"
	"github.com/kybernate/kybernate/internal/registry"
)

// Annotations used by Kybernate.
const (
	// AnnotationIsolation on a pod chooses strict (default) or migratable.
	AnnotationIsolation = "kybernate.io/isolation"
	// AnnotationVisibleGPUs on a container records the GPUs it sees, in the
	// order of CUDA_VISIBLE_DEVICES. It lets the agent recover after a restart.
	AnnotationVisibleGPUs = "kybernate.io/visible-gpus"
	// AnnotationGPUCount on a container records how many GPUs it requested.
	// The device plugin of the lease resource sets it, so the NRI handlers
	// need not ask the API server for the pod. A pod cannot set annotations
	// of its containers, unlike their environment, so only a container that
	// requested the resource has it.
	AnnotationGPUCount = "kybernate.io/gpu-count"
	// LabelNode on a GPUWorkload names the node it runs on.
	LabelNode = "kybernate.io/node"
)

// Defaults.
const (
	DefaultRuntimeClass = "kybernate"
	DefaultResourceName = "kybernate.io/gpu"
)

// Checkpointer suspends and restores processes. checkpoint.Driver and
// checkpoint.Tool implement it.
type Checkpointer interface {
	State(ctx context.Context, pid int) (string, error)
	Lock(ctx context.Context, pid int) error
	Checkpoint(ctx context.Context, pid int) error
	Restore(ctx context.Context, pid int, deviceMap map[string]string) error
	Unlock(ctx context.Context, pid int) error
}

// ProcessFinder lists the processes of a container. checkpoint.Procfs
// implements it.
type ProcessFinder interface {
	ContainerPIDs(containerID string) ([]int, error)
}

// Manager is the NRI plugin and the workload controller of one node.
type Manager struct {
	Client client.Client
	// Pods, if set, reads the pods of this node from a cache. The handlers
	// of containerd's NRI must answer within seconds, also while the API
	// server is slow; Client is asked only for pods not in the cache yet.
	Pods     client.Reader
	NodeName string
	// RuntimeClass selects the pods whose containers get leases.
	RuntimeClass string
	// ResourceName is the extended resource a container requests GPUs with.
	ResourceName string
	// CDIKind is the CDI device kind of the GPUs.
	CDIKind string
	Leases  *lease.Manager
	Tool    Checkpointer
	Procs   ProcessFinder
	// GPUUsers, if set, lists the GPUs every process of the node uses, by
	// PID, as the driver reports them, whatever API the process uses.
	GPUUsers func() (map[int][]string, error)
	// LaunchJob is the host path of cuda-checkpoint. If set, containers with
	// two or more GPUs are launched through it as a job, see AnnotationLaunchJob.
	LaunchJob string
	// Launcher is the host path of kybernate-launch, which jobs start
	// through; empty starts the command directly under cuda-checkpoint.
	Launcher string
	// Parker moves containers to disk and back. Without it, and without
	// ImageDir, the disk tier is off.
	Parker Parker
	// ImageDir is the directory of the images on the node's disk, the same
	// path on the host and in the node agent's container.
	ImageDir string
	// ShimHandler is the containerd runtime handler of Kybernate's shim,
	// "kybernate" by default.
	ShimHandler string
	// DiskBudget limits the size of all images in bytes; 0 means no limit.
	DiskBudget int64
	// NamespaceDiskBudget limits the size of the images of each namespace in
	// bytes; 0 means no limit.
	NamespaceDiskBudget int64
	// RAMBudget limits the host memory of suspended workloads in bytes; 0
	// means no limit. A suspend that would exceed it first writes the
	// longest-suspended workloads to disk, if the disk tier is on.
	RAMBudget int64
	// MemInfo is the kernel's report of the host memory, /proc/meminfo by
	// default.
	MemInfo string
	Log     *slog.Logger
	// Now returns the current time. It defaults to time.Now.
	Now func() time.Time
	// Registry, if set, takes images of models and exported workloads.
	Registry *registry.Client
	// Profile returns the profile of the node. Images move through the
	// registry only between nodes with the same complete profile.
	Profile func() *v1alpha1.NodeProfile
	// OnChange, if set, is called after a workload was suspended or resumed,
	// so that the node's inventory shows the new GPU memory. It must not block.
	OnChange func()

	mu         sync.Mutex
	containers map[string]*container // by container ID
	phases     map[podKey]v1alpha1.WorkloadPhase
	messages   map[podKey]string
	durations  map[podKey][4]string // last suspend, resume, park and restore seconds
	peers      map[string][]string  // GPUs with peer-to-peer access, by UUID
	images     map[podKey]string    // image name of workloads on or from disk
	initial    map[podKey]v1alpha1.WorkloadState
	refused    map[podKey]refusal // a state change that failed and is not retried
	suspended  map[podKey]time.Time
	gpuMemory  map[string]int64 // used memory of every GPU, by UUID
	cache      imageCache
	transfers  transferState
	exports    map[podKey]*v1alpha1.WorkloadExport // nil clears the export in the status
	exporting  map[podKey]bool
	migrated   map[podKey]migration
	returning  map[podKey]time.Time // interrupted moves to or from disk
	synced     bool                 // containerd has listed the containers
	kick       chan struct{}
	nri        atomic.Pointer[nriState]
}

// podKey identifies a pod. The UID tells apart pods of the same name: one
// deleted by force can still run while its successor starts.
type podKey struct {
	Namespace, Name string
	UID             types.UID
}

// container is the lease state of one container with GPUs.
type container struct {
	Pod       podKey
	Name      string
	ID        string
	Isolation v1alpha1.Isolation
	Count     int
	// Visible are the GPUs the processes see, Physical the physical GPUs
	// behind them right now, Leased the GPUs held at the moment.
	Visible, Physical, Leased []string
	// Devices are the GPUs whose devices the container has, if they differ
	// from Visible: a container restored from an image has every pool GPU.
	Devices []string
	// Job reports that the container was launched through cuda-checkpoint.
	Job bool
	// Shim reports that the container runs with Kybernate's containerd shim,
	// which the disk tier needs.
	Shim bool
	// Unverified reports that the container ran before the agent started and
	// that its GPUs are not known yet, see recoverPod.
	Unverified bool
	// Orphan reports that the pod is deleted while the container still runs.
	Orphan bool
}

func (m *Manager) init() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.containers == nil {
		m.containers = map[string]*container{}
		m.phases = map[podKey]v1alpha1.WorkloadPhase{}
		m.messages = map[podKey]string{}
		m.images = map[podKey]string{}
		m.initial = map[podKey]v1alpha1.WorkloadState{}
		m.refused = map[podKey]refusal{}
		m.suspended = map[podKey]time.Time{}
		m.exports = map[podKey]*v1alpha1.WorkloadExport{}
		m.exporting = map[podKey]bool{}
		m.migrated = map[podKey]migration{}
		m.returning = map[podKey]time.Time{}
		m.kick = make(chan struct{}, 1)
	}
}

// Kick asks the controller to reconcile soon, for example after the pool
// changed and a waiting workload may resume.
func (m *Manager) Kick() {
	m.init()
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *Manager) runtimeClass() string {
	if m.RuntimeClass == "" {
		return DefaultRuntimeClass
	}
	return m.RuntimeClass
}

func (m *Manager) resourceName() corev1.ResourceName {
	if m.ResourceName == "" {
		return DefaultResourceName
	}
	return corev1.ResourceName(m.ResourceName)
}

// gpuRequest returns how many GPUs a container of a Kybernate pod requests,
// and the pod's isolation. It returns 0 for other pods.
func (m *Manager) gpuRequest(pod *corev1.Pod, containerName string) (int, v1alpha1.Isolation, error) {
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != m.runtimeClass() {
		return 0, "", nil
	}
	isolation := v1alpha1.Isolation(pod.Annotations[AnnotationIsolation])
	switch isolation {
	case "":
		isolation = v1alpha1.IsolationStrict
	case v1alpha1.IsolationStrict, v1alpha1.IsolationMigratable:
	default:
		return 0, "", fmt.Errorf("unknown isolation %q in the annotation %s, use strict or migratable", isolation, AnnotationIsolation)
	}
	for _, c := range pod.Spec.Containers {
		if c.Name != containerName {
			continue
		}
		q, ok := c.Resources.Limits[m.resourceName()]
		if !ok {
			q, ok = c.Resources.Requests[m.resourceName()]
		}
		if !ok {
			return 0, isolation, nil
		}
		return int(q.Value()), isolation, nil
	}
	return 0, isolation, nil
}

// lease takes GPUs for a new container and returns the GPUs it sees, leased
// ones first.
func (m *Manager) lease(c *container) error {
	m.mu.Lock()
	wait := m.unverified()
	m.mu.Unlock()
	if wait {
		m.Kick()
		return errUnverified
	}
	leased, err := m.Leases.Acquire(m.holder(c), c.Count, nil, nil)
	if err != nil {
		return err
	}
	visible := slices.Clone(leased)
	if c.Isolation == v1alpha1.IsolationMigratable {
		for _, g := range m.Leases.Pool() {
			if !slices.Contains(visible, g.UUID) {
				visible = append(visible, g.UUID)
			}
		}
	}
	c.Leased = leased
	c.Visible = visible
	c.Physical = slices.Clone(visible)
	return nil
}

func (m *Manager) cdiKind() string {
	if m.CDIKind == "" {
		return "nvidia.com/gpu"
	}
	return m.CDIKind
}

func shortList(gpus []string) string { return strings.Join(gpus, ",") }

func parseCount(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

// LeaseHolders returns, per leased GPU, the container that holds it. The
// lease manager is the source, so a lease shows from the moment it is taken.
func (m *Manager) LeaseHolders() map[string]v1alpha1.PodReference {
	out := map[string]v1alpha1.PodReference{}
	for g, h := range m.Leases.Leases() {
		out[g] = v1alpha1.PodReference{Namespace: h.Namespace, Name: h.Pod, Container: h.Container}
	}
	return out
}

func (m *Manager) changed() {
	if m.OnChange != nil {
		m.OnChange()
	}
}

// ensure the checkpoint package satisfies the interfaces.
var (
	_ Checkpointer  = checkpoint.Tool{}
	_ Checkpointer  = (*checkpoint.Driver)(nil)
	_ ProcessFinder = checkpoint.Procfs{}
	_ JobReader     = checkpoint.Procfs{}
	_ MemoryReader  = checkpoint.Procfs{}
)
