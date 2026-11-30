package workload

import (
	"fmt"
	"path"
	"slices"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
)

// Tensor-parallel ranks on GPUs with peer-to-peer access share GPU memory
// through CUDA IPC. cuda-checkpoint saves that memory only in processes it
// launched itself as a job: it creates a job file and names it in
// CUDA_CHECKPOINT_JOB_FILE, and the CUDA driver of every process of the job
// keeps that file open. Without it, locking such a process hangs and the
// workload breaks.

const (
	// AnnotationLaunchJob on a pod turns launching its GPU containers through
	// cuda-checkpoint on ("true") or off ("false"). By default containers
	// with two or more GPUs are launched that way.
	AnnotationLaunchJob = "kybernate.io/launch-job"
	// AnnotationLaunchedAsJob on a container records that it was launched
	// through cuda-checkpoint.
	AnnotationLaunchedAsJob = "kybernate.io/launched-as-job"
	// LaunchJobPath is where the host's cuda-checkpoint appears in the container.
	LaunchJobPath = "/.kybernate/cuda-checkpoint"
	// LauncherPath is where kybernate-launch appears in the container. It
	// copies the job file to a regular file the processes of the container
	// may open, and starts the container's command.
	LauncherPath = "/.kybernate/launch"

	envP2PDisable = "NCCL_P2P_DISABLE"
)

// JobReader tells whether a process belongs to a cuda-checkpoint job and
// reads its environment. checkpoint.Procfs implements it.
type JobReader interface {
	InCheckpointJob(pid int) (bool, error)
	Environ(pid int) (map[string]string, error)
}

// launchJob wraps the command of a container in cuda-checkpoint --launch-job
// and mounts the host's cuda-checkpoint for it. It returns false if the
// container is not launched that way.
func (m *Manager) launchJob(pod *corev1.Pod, c *container, ctr *api.Container, adj *api.ContainerAdjustment) bool {
	if m.LaunchJob == "" {
		return false
	}
	switch pod.Annotations[AnnotationLaunchJob] {
	case "false":
		return false
	case "true":
	default:
		if c.Count < 2 {
			return false
		}
	}
	args := ctr.GetArgs()
	if len(args) == 0 {
		m.Log.Warn("cannot launch a container without a command through cuda-checkpoint", "pod", c.Pod.Namespace+"/"+c.Pod.Name, "container", c.Name)
		return false
	}
	if path.Base(args[0]) == "cuda-checkpoint" && slices.Contains(args, "--launch-job") {
		return true // the image or the pod already does it
	}
	m.mountLaunchJob(adj)
	wrap := []string{LaunchJobPath, "--launch-job"}
	if m.Launcher != "" {
		wrap = append(wrap, LauncherPath)
	}
	adj.SetArgs(append(wrap, args...))
	adj.AddAnnotation(AnnotationLaunchedAsJob, "true")
	return true
}

// mountLaunchJob mounts cuda-checkpoint and kybernate-launch from the host.
func (m *Manager) mountLaunchJob(adj *api.ContainerAdjustment) {
	adj.AddMount(&api.Mount{Source: m.LaunchJob, Destination: LaunchJobPath, Type: "bind", Options: []string{"rbind", "ro"}})
	if m.Launcher != "" {
		adj.AddMount(&api.Mount{Source: m.Launcher, Destination: LauncherPath, Type: "bind", Options: []string{"rbind", "ro"}})
	}
}

// SetPeerToPeer records which GPUs of the node can access each other's
// memory directly, by UUID. The agent calls it after every inventory.
func (m *Manager) SetPeerToPeer(peers map[string][]string) {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.peers = peers
}

// peerToPeer reports whether any two of the GPUs have peer-to-peer access.
func (m *Manager) peerToPeer(gpus []string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, g := range gpus {
		for _, p := range m.peers[g] {
			if p != g && slices.Contains(gpus, p) {
				return true
			}
		}
	}
	return false
}

// checkJob refuses to suspend a container whose ranks may share GPU memory
// through CUDA IPC but were not launched as a cuda-checkpoint job.
func (m *Manager) checkJob(c *container, pids []int) error {
	jobs, ok := m.Procs.(JobReader)
	if !ok || len(pids) == 0 {
		return nil
	}
	m.mu.Lock()
	gpus := slices.Clone(c.Physical[:min(c.Count, len(c.Physical))])
	m.mu.Unlock()
	if len(gpus) < 2 || !m.peerToPeer(gpus) {
		return nil
	}
	for _, pid := range pids {
		in, err := jobs.InCheckpointJob(pid)
		if err != nil || in {
			continue // in a job, or the process ended meanwhile
		}
		if e, err := jobs.Environ(pid); err == nil && e[envP2PDisable] == "1" {
			continue
		}
		return fmt.Errorf("container %s uses GPUs with peer-to-peer access but was not launched through cuda-checkpoint --launch-job; "+
			"suspending it would break it. Recreate the pod (Kybernate launches multi-GPU containers that way, see the annotation %s) or set %s=1",
			c.Name, AnnotationLaunchJob, envP2PDisable)
	}
	return nil
}
