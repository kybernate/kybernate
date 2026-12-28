package workload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/lease"
)

// A GPU counts as free only when the processes of its last holder prove it:
// they ended, or the driver reports each of them as checkpointed. What the
// node agent remembers, or wrote into a status before it restarted, only
// tells where to look.

// returnTimeout bounds how long the agent tries to get a container back that
// was moving to or from disk when the agent lost track of it.
const returnTimeout = 30 * time.Minute

// processes is what the driver reports about the processes of a container.
type processes struct {
	all          []int
	running      []int
	locked       []int
	checkpointed []int
	// bad are CUDA processes in a state nobody can continue from, or whose
	// state the driver does not tell.
	bad []int
	why error
	// gpus are the GPUs the processes hold according to the driver.
	gpus []string
}

// cuda is the number of processes that use CUDA.
func (p *processes) cuda() int {
	return len(p.running) + len(p.locked) + len(p.checkpointed) + len(p.bad)
}

// holds reports whether a process may hold GPU memory.
func (p *processes) holds() bool {
	return len(p.running)+len(p.locked)+len(p.bad)+len(p.gpus) > 0
}

// gpuUsers returns the GPUs every process of the node uses, by PID. It
// returns nil if the driver cannot tell.
func (m *Manager) gpuUsers() map[int][]string {
	if m.GPUUsers == nil {
		return nil
	}
	users, err := m.GPUUsers()
	if err != nil {
		m.Log.Warn("reading which processes use the GPUs failed", "error", err)
		return nil
	}
	return users
}

// observe asks the driver for the state of every process of a container.
func (m *Manager) observe(ctx context.Context, c *container, users map[int][]string) (*processes, error) {
	pids, err := m.Procs.ContainerPIDs(c.ID)
	if err != nil {
		return nil, fmt.Errorf("finding the processes of %s: %w", c.Name, err)
	}
	p := &processes{all: pids}
	for _, pid := range pids {
		for _, g := range users[pid] {
			if !slices.Contains(p.gpus, g) {
				p.gpus = append(p.gpus, g)
			}
		}
		st, err := m.Tool.State(ctx, pid)
		switch {
		case errors.Is(err, checkpoint.ErrStateUnknown):
			p.bad, p.why = append(p.bad, pid), err
		case err != nil: // does not use CUDA
		case st == checkpoint.StateRunning:
			p.running = append(p.running, pid)
		case st == checkpoint.StateLocked:
			p.locked = append(p.locked, pid)
		case st == checkpoint.StateCheckpointed:
			p.checkpointed = append(p.checkpointed, pid)
		default:
			p.bad, p.why = append(p.bad, pid), fmt.Errorf("the CUDA state of process %d is %q", pid, st)
		}
	}
	return p, nil
}

// Recovered reports whether the agent knows the leases of the containers
// that ran before it started.
func (m *Manager) Recovered() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.synced && !m.unverified()
}

// unverified reports whether a container was found whose GPUs are not known
// yet. Callers hold m.mu.
func (m *Manager) unverified() bool {
	for _, c := range m.containers {
		if c.Unverified {
			return true
		}
	}
	return false
}

// recorded applies the GPUs of a status to a container, if they are
// plausible. A strict container needs no status: it runs on the GPUs it sees.
func (m *Manager) recorded(c *container, w *v1alpha1.GPUWorkload) {
	if w == nil || c.Isolation == v1alpha1.IsolationStrict {
		return
	}
	reach := slices.Concat(c.Visible, c.Devices)
	plausible := func(gpus []string, n int) bool {
		if len(gpus) != n {
			return false
		}
		for i, g := range gpus {
			if !slices.Contains(reach, g) || slices.Contains(gpus[:i], g) {
				return false
			}
		}
		return true
	}
	for _, cl := range w.Status.Containers {
		if cl.Name != c.Name || cl.ContainerID != c.ID {
			continue
		}
		if plausible(cl.PhysicalGPUs, len(c.Visible)) {
			c.Physical = slices.Clone(cl.PhysicalGPUs)
		} else {
			m.Log.Warn("the status of a workload names GPUs its container cannot have", "pod", c.Pod.String(), "container", c.Name, "gpus", cl.PhysicalGPUs)
		}
		if plausible(cl.LeasedGPUs, c.Count) {
			c.Leased = slices.Clone(cl.LeasedGPUs)
		}
	}
}

// recordedWorkload returns the GPUWorkload of exactly this pod, or nil.
func (m *Manager) recordedWorkload(ctx context.Context, key podKey) (*v1alpha1.GPUWorkload, error) {
	if key.Name == "" {
		return nil, nil
	}
	w, err := m.getWorkload(ctx, key)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case len(w.OwnerReferences) > 0 && !ownedBy(w, key.UID):
		return nil, nil
	}
	return w, nil
}

// recoverPod finds out what the containers of a pod do that ran before the
// agent started, and records their leases. Until it has done so for every
// container, no GPU is leased anew.
func (m *Manager) recoverPod(ctx context.Context, key podKey, cs []*container) error {
	w, err := m.recordedWorkload(ctx, key)
	if err != nil {
		if slices.ContainsFunc(cs, func(c *container) bool { return c.Isolation != v1alpha1.IsolationStrict }) {
			return fmt.Errorf("reading the GPUs of a workload after the start of the agent: %w", err)
		}
		m.Log.Warn("reading a GPUWorkload failed, going by the processes alone", "pod", key.String(), "error", err)
	}
	var phase v1alpha1.WorkloadPhase
	desired := v1alpha1.WorkloadRunning
	if w != nil {
		phase = w.Status.Phase
		if w.Spec.State != "" {
			desired = w.Spec.State
		}
	}
	fromImage := slices.ContainsFunc(cs, func(c *container) bool { return c.Devices != nil })
	if phase == "" && fromImage {
		phase = v1alpha1.PhaseRestoring
	}

	users := m.gpuUsers()
	seen := make([]*processes, len(cs))
	var pids, cuda, checkpointed, held, gone int
	for i, c := range cs {
		m.mu.Lock()
		c.Leased = nil
		m.recorded(c, w)
		m.mu.Unlock()
		if seen[i], err = m.observe(ctx, c, users); err != nil {
			return err
		}
		pids += len(seen[i].all)
		cuda += seen[i].cuda()
		checkpointed += len(seen[i].checkpointed)
		if seen[i].holds() {
			held++
		}
		if len(seen[i].all) == 0 {
			gone++
		}
	}

	moving := phase == v1alpha1.PhaseParking || (phase == v1alpha1.PhaseRestoring && !fromImage)
	next, message := phase, ""
	hold := false
	switch {
	case held > 0:
		hold = true
		next, message = m.recoverHeld(ctx, cs, seen, phase, desired)
	case moving:
		// Partly or completely on disk, or on the way: processes that exist
		// may be those CRIU is still writing or reading. The shim knows.
		next = v1alpha1.PhaseParking
		m.mu.Lock()
		m.returning[key] = m.now()
		m.mu.Unlock()
	case pids == 0 && phase == v1alpha1.PhaseExporting:
		next = v1alpha1.PhaseDisk
		if exported, err := m.offered(ctx, key); err != nil {
			return err
		} else if exported {
			next = v1alpha1.PhaseExported
		}
	case pids == 0 && (phase == v1alpha1.PhaseDisk || phase == v1alpha1.PhaseExported):
	case phase == v1alpha1.PhaseRestoring, phase == v1alpha1.PhaseSuspended, phase == v1alpha1.PhaseWaiting:
		// Restoring from an image: suspended once CRIU is done.
		if phase == v1alpha1.PhaseRestoring && !fromImage {
			next = v1alpha1.PhaseSuspended
		}
	case phase == v1alpha1.PhaseFailed:
		hold = checkpointed == 0
		message = w.Status.Message
	case checkpointed > 0:
		next = v1alpha1.PhaseSuspended
	default:
		// No process uses CUDA yet, or the container has not started.
		hold, next = true, v1alpha1.PhaseRunning
	}

	for i, c := range cs {
		m.mu.Lock()
		if !hold {
			c.Leased = nil
		} else if len(c.Leased) == 0 {
			c.Leased = slices.Clone(c.Physical[:min(c.Count, len(c.Physical))])
		}
		leased := slices.Clone(c.Leased)
		m.mu.Unlock()
		if !hold {
			m.Leases.Release(c.ID)
			continue
		}
		h := m.holder(c)
		// The driver has the last word on where the processes are.
		for _, g := range seen[i].gpus {
			if !slices.Contains(leased, g) {
				leased = append(leased, g)
				next = v1alpha1.PhaseFailed
				message = fmt.Sprintf("container %s uses GPU %s, which its records do not name; delete the pod", c.Name, g)
			}
		}
		for _, g := range leased {
			if err := m.Leases.Claim(h, []string{g}); err != nil {
				next, message = v1alpha1.PhaseFailed, fmt.Sprintf("container %s may use a GPU of another workload: %v; delete the pod", c.Name, err)
				m.Log.Error("recovering a lease failed", "pod", key.String(), "container", c.Name, "error", err)
			}
		}
		m.mu.Lock()
		c.Leased = leased
		m.mu.Unlock()
	}

	m.mu.Lock()
	m.phases[key], m.messages[key] = next, message
	if next == v1alpha1.PhaseSuspended || next == v1alpha1.PhaseWaiting {
		if _, ok := m.suspended[key]; !ok {
			m.suspended[key] = m.now()
		}
	}
	for _, c := range cs {
		c.Unverified = false
	}
	m.mu.Unlock()
	m.Log.Info("workload recovered", "pod", key.String(), "recorded", phase, "phase", next, "message", message, "processes", pids, "cuda", cuda)
	m.changed()
	return nil
}

// recoverHeld recovers a pod whose processes hold GPUs. An interrupted
// resume is completed. An interrupted suspend is undone, unless the workload
// shall be suspended anyway.
func (m *Manager) recoverHeld(ctx context.Context, cs []*container, seen []*processes, phase v1alpha1.WorkloadPhase, desired v1alpha1.WorkloadState) (v1alpha1.WorkloadPhase, string) {
	moves := map[string]move{}
	mixed := false
	for i, c := range cs {
		m.mu.Lock()
		target := slices.Clone(c.Leased)
		if len(target) != c.Count || (phase != v1alpha1.PhaseResuming && phase != v1alpha1.PhaseFailed) {
			target = slices.Clone(c.Physical[:min(c.Count, len(c.Physical))])
		}
		c.Leased = target
		m.mu.Unlock()
		p := seen[i]
		if len(p.bad) > 0 {
			return v1alpha1.PhaseFailed, fmt.Sprintf("the node agent cannot tell the state of the processes after its start: %v; delete the pod", p.why)
		}
		mixed = mixed || len(p.locked)+len(p.checkpointed) > 0
		if phase == v1alpha1.PhaseResuming {
			mv, err := m.plan(c, target)
			if err != nil {
				return v1alpha1.PhaseFailed, "the GPUs of an interrupted resume cannot be told: " + err.Error() + "; delete the pod"
			}
			moves[c.ID] = mv
		}
	}
	if phase == v1alpha1.PhaseFailed {
		return phase, "the node agent restarted while the workload had failed; delete the pod"
	}
	if phase != v1alpha1.PhaseResuming && (!mixed || desired != v1alpha1.WorkloadRunning) {
		return v1alpha1.PhaseRunning, ""
	}
	// The leases must be on record before a process moves.
	for _, c := range cs {
		if err := m.Leases.Claim(m.holder(c), c.Leased); err != nil {
			return v1alpha1.PhaseFailed, "the GPUs of the workload are taken: " + err.Error() + "; delete the pod"
		}
	}
	if _, err := m.bringUp(ctx, cs, moves); err != nil {
		return v1alpha1.PhaseFailed, "continuing the workload after the start of the node agent failed: " + err.Error() + "; delete the pod"
	}
	return v1alpha1.PhaseRunning, ""
}

// bringBack asks the shim to restore containers that were moving to or from
// disk when the agent lost track of them. The shim waits for a move that
// still runs and does nothing for a container that is back. Shims of 0.12 and
// older refuse both, so this is tried again until returnTimeout.
func (m *Manager) bringBack(ctx context.Context, key podKey, cs []*container) {
	m.mu.Lock()
	since, ok := m.returning[key]
	m.mu.Unlock()
	if !ok {
		return
	}
	done := func(phase v1alpha1.WorkloadPhase, msg string) {
		m.mu.Lock()
		delete(m.returning, key)
		m.mu.Unlock()
		m.setPhase(key, phase, msg)
	}
	if m.Parker == nil {
		done(v1alpha1.PhaseFailed, "the workload is on disk, but "+m.diskReady()+"; delete the pod")
		return
	}
	for _, c := range cs {
		if err := m.Parker.Restore(ctx, c.ID); err != nil && !m.checkpointed(ctx, c) {
			if m.now().Sub(since) > returnTimeout {
				done(v1alpha1.PhaseFailed, fmt.Sprintf("reading %s back from disk failed: %v; delete the pod", c.Name, err))
				return
			}
			m.setPhase(key, v1alpha1.PhaseParking, fmt.Sprintf("the move of %s to or from disk was interrupted, trying to get it back: %v", c.Name, err))
			return
		}
	}
	done(v1alpha1.PhaseSuspended, "")
	m.mu.Lock()
	m.suspended[key] = m.now()
	m.mu.Unlock()
	m.Log.Info("workload is back after an interrupted move to or from disk", "pod", key.String())
}

// checkpointed reports whether the container has processes with their GPU
// memory in host memory, so CRIU has brought them back completely: until
// then, they do not answer the driver.
func (m *Manager) checkpointed(ctx context.Context, c *container) bool {
	pids, err := m.Procs.ContainerPIDs(c.ID)
	if err != nil {
		return false
	}
	for _, pid := range pids {
		if st, err := m.Tool.State(ctx, pid); err == nil && st == checkpoint.StateCheckpointed {
			return true
		}
	}
	return false
}

// sweep looks after a suspended workload: a process that started to use a
// GPU after the suspend is suspended as well, and a container whose
// processes are gone went to disk although the agent was told otherwise.
func (m *Manager) sweep(ctx context.Context, key podKey, cs []*container, users map[int][]string) {
	for _, c := range cs {
		pids, err := m.Procs.ContainerPIDs(c.ID)
		if err != nil {
			continue
		}
		if len(pids) == 0 && c.Shim && m.Parker != nil {
			m.mu.Lock()
			m.returning[key] = m.now()
			m.mu.Unlock()
			m.setPhase(key, v1alpha1.PhaseParking, "")
			return
		}
		for _, pid := range pids {
			gpus := users[pid]
			if len(gpus) == 0 {
				continue
			}
			st, err := m.Tool.State(ctx, pid)
			if err == nil && st == checkpoint.StateRunning {
				if err = m.Tool.Lock(ctx, pid); err == nil {
					st = checkpoint.StateLocked
				}
			}
			if err == nil && st == checkpoint.StateLocked {
				err = m.Tool.Checkpoint(ctx, pid)
			}
			if err == nil {
				m.Log.Info("suspended a process that began to use a GPU of a suspended workload", "pod", key.String(), "container", c.Name, "pid", pid, "gpus", gpus)
				continue
			}
			for _, g := range gpus {
				if err := m.Leases.Claim(m.holder(c), []string{g}); err != nil {
					m.Log.Error("a process uses a GPU leased to another workload", "pod", key.String(), "container", c.Name, "pid", pid, "error", err)
					continue
				}
				m.mu.Lock()
				if !slices.Contains(c.Leased, g) {
					c.Leased = append(c.Leased, g)
				}
				m.mu.Unlock()
			}
			m.setPhase(key, v1alpha1.PhaseFailed, fmt.Sprintf("process %d of container %s uses GPU %s although the workload is suspended, and cannot be suspended: %v; delete the pod",
				pid, c.Name, strings.Join(gpus, ", "), err))
			return
		}
	}
}

// orphaned handles the containers of a pod the API server no longer has.
// containerd can lose a container without telling NRI, so their leases must
// not outlive them. But a pod deleted by force, or on a node that was out of
// reach, may still run: it keeps its GPUs until its processes are gone.
func (m *Manager) orphaned(key podKey, cs []*container) {
	for _, c := range cs {
		pids, err := m.Procs.ContainerPIDs(c.ID)
		if err == nil && len(pids) == 0 {
			m.forget(c.ID, "pod deleted")
			continue
		}
		m.mu.Lock()
		first := !c.Orphan
		c.Orphan = true
		m.mu.Unlock()
		if first {
			m.Log.Warn("the pod is deleted, but its container still runs; it keeps its GPUs until its processes end",
				"pod", key.String(), "container", c.Name, "id", c.ID, "processes", len(pids), "error", err)
		}
	}
}

// dropGone forgets what the manager remembers about pods that are gone.
func (m *Manager) dropGone(ctx context.Context) {
	m.mu.Lock()
	keys := map[podKey]bool{}
	for k := range m.phases {
		keys[k] = true
	}
	for _, c := range m.containers {
		delete(keys, c.Pod)
	}
	m.mu.Unlock()
	for k := range keys {
		if _, err := m.getPod(ctx, k.Namespace, k.Name, k.UID); !apierrors.IsNotFound(err) {
			continue
		}
		m.mu.Lock()
		delete(m.phases, k)
		delete(m.messages, k)
		delete(m.durations, k)
		delete(m.images, k)
		delete(m.initial, k)
		delete(m.refused, k)
		delete(m.suspended, k)
		delete(m.returning, k)
		delete(m.exports, k)
		delete(m.migrated, k)
		m.mu.Unlock()
	}
}

func (m *Manager) holder(c *container) lease.Holder {
	return lease.Holder{Namespace: c.Pod.Namespace, Pod: c.Pod.Name, Container: c.Name, ContainerID: c.ID}
}

func keyOf(pod *corev1.Pod) podKey {
	return podKey{Namespace: pod.Namespace, Name: pod.Name, UID: pod.UID}
}

func (k podKey) String() string { return k.Namespace + "/" + k.Name }

func (k podKey) named() types.NamespacedName {
	return types.NamespacedName{Namespace: k.Namespace, Name: k.Name}
}
