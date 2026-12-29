package workload

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/lease"
)

// reconcileInterval retries waiting workloads and repairs missed events.
const reconcileInterval = 10 * time.Second

// Run reconciles the workloads of the node until ctx ends.
func (m *Manager) Run(ctx context.Context) error {
	m.init()
	if wc, ok := m.Client.(client.WithWatch); ok {
		go m.watchWorkloads(ctx, wc)
	}
	ticker := time.NewTicker(reconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-m.kick:
		}
		m.ReconcileAll(ctx)
	}
}

// watchWorkloads kicks the controller when the spec of a GPUWorkload of this
// node changes. Status updates do not change the generation and are ignored.
func (m *Manager) watchWorkloads(ctx context.Context, c client.WithWatch) {
	generations := map[types.NamespacedName]int64{}
	for ctx.Err() == nil {
		w, err := c.Watch(ctx, &v1alpha1.GPUWorkloadList{}, client.MatchingLabels{LabelNode: m.NodeName})
		if err != nil {
			m.Log.Warn("watching GPUWorkloads failed, retrying", "error", err)
			sleep(ctx, 5*time.Second)
			continue
		}
		for ev := range w.ResultChan() {
			if ev.Type == watch.Error {
				break
			}
			gw, ok := ev.Object.(*v1alpha1.GPUWorkload)
			if !ok {
				continue
			}
			key := types.NamespacedName{Namespace: gw.Namespace, Name: gw.Name}
			if ev.Type == watch.Deleted {
				delete(generations, key)
				continue
			}
			if generations[key] != gw.Generation {
				generations[key] = gw.Generation
				m.Kick()
			}
		}
		w.Stop()
		sleep(ctx, time.Second)
	}
}

// ReconcileAll brings every workload of the node to its desired state.
func (m *Manager) ReconcileAll(ctx context.Context) {
	m.init()
	m.mu.Lock()
	pods := map[podKey][]*container{}
	for _, c := range m.containers {
		pods[c.Pod] = append(pods[c.Pod], c)
	}
	m.mu.Unlock()
	// First find out what ran before the agent started: until all of it is
	// known, no GPU may be leased.
	for key, cs := range pods {
		slices.SortFunc(cs, func(a, b *container) int { return compare(a.Name, b.Name) })
		if !m.anyUnverified(cs) {
			continue
		}
		if err := m.recoverPod(ctx, key, cs); err != nil {
			m.Log.Warn("recovering a GPU workload failed, trying again", "pod", key.String(), "error", err)
			delete(pods, key)
		}
	}
	m.mu.Lock()
	wait := m.unverified()
	m.mu.Unlock()
	if wait {
		return
	}
	var users map[int][]string
	if m.anySuspended() {
		users = m.gpuUsers()
	}
	for key, cs := range pods {
		if p := m.phase(key); p == v1alpha1.PhaseSuspended || p == v1alpha1.PhaseWaiting {
			m.sweep(ctx, key, cs, users)
		}
	}
	for key, cs := range pods {
		if err := m.reconcile(ctx, key, cs); err != nil {
			m.Log.Warn("reconciling a GPU workload failed", "pod", key.String(), "error", err)
		}
	}
	m.dropGone(ctx)
}

func (m *Manager) anyUnverified(cs []*container) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.ContainsFunc(cs, func(c *container) bool { return c.Unverified })
}

func (m *Manager) anySuspended() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, p := range m.phases {
		if p == v1alpha1.PhaseSuspended || p == v1alpha1.PhaseWaiting {
			return true
		}
	}
	return false
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (m *Manager) reconcile(ctx context.Context, key podKey, cs []*container) error {
	if key.Name == "" {
		m.orphaned(key, cs)
		return nil
	}
	if _, err := m.getPod(ctx, key.Namespace, key.Name, key.UID); apierrors.IsNotFound(err) {
		m.orphaned(key, cs)
		return nil
	}
	m.bringBack(ctx, key, cs)
	w, err := m.ensureWorkload(ctx, key, key.UID)
	if err != nil {
		return err
	}
	desired := w.Spec.State
	if desired == "" {
		desired = v1alpha1.WorkloadRunning
	}
	// A refused change is not tried again until the spec changes.
	m.mu.Lock()
	refused, ok := m.refused[key]
	if ok && refused != (refusal{w.Generation, desired}) {
		delete(m.refused, key)
		ok = false
	}
	m.mu.Unlock()
	if ok {
		return m.writeStatus(ctx, key, cs)
	}
	phase := m.phase(key)
	if phase == v1alpha1.PhaseRestoring && m.restoredFromImage(cs) {
		// A new container restored from an image: suspended once CRIU has
		// brought its processes back.
		if !m.processesBack(ctx, cs) {
			return m.writeStatus(ctx, key, cs)
		}
		m.setPhase(key, v1alpha1.PhaseSuspended, "")
		phase = v1alpha1.PhaseSuspended
	}
	if phase == v1alpha1.PhaseDisk && desired != v1alpha1.WorkloadDisk && desired != v1alpha1.WorkloadExported {
		// An export whose end the agent did not see may have been taken.
		exported, err := m.offered(ctx, key)
		if err != nil {
			return fmt.Errorf("checking whether another pod continues the workload: %w", err)
		}
		if exported {
			m.setPhase(key, v1alpha1.PhaseExported, "")
			phase = v1alpha1.PhaseExported
		}
	}
	if (phase == v1alpha1.PhaseExported || phase == v1alpha1.PhaseExporting) && desired != v1alpha1.WorkloadExported {
		// Another state for an exported workload: it runs in this pod again
		// only if no other pod took it.
		if phase == v1alpha1.PhaseExporting || !m.takeBack(ctx, key) {
			return m.writeStatus(ctx, key, cs)
		}
		phase = m.phase(key)
	}
	if phase == v1alpha1.PhaseWaiting && desired != v1alpha1.WorkloadRunning {
		// Still checkpointed: just stop waiting for GPUs.
		m.setPhase(key, v1alpha1.PhaseSuspended, "")
		phase = v1alpha1.PhaseSuspended
	}
	switch desired {
	case v1alpha1.WorkloadSuspended:
		switch phase {
		case v1alpha1.PhaseRunning:
			m.suspend(ctx, key, cs)
		case v1alpha1.PhaseDisk:
			m.unpark(ctx, key, cs, w)
		}
	case v1alpha1.WorkloadDisk:
		if phase == v1alpha1.PhaseRunning {
			m.suspend(ctx, key, cs)
			phase = m.phase(key)
		}
		if phase == v1alpha1.PhaseSuspended {
			m.park(ctx, key, cs, w)
		}
	case v1alpha1.WorkloadRunning:
		if phase == v1alpha1.PhaseDisk && m.unpark(ctx, key, cs, w) {
			phase = m.phase(key)
		}
		if phase == v1alpha1.PhaseSuspended || phase == v1alpha1.PhaseWaiting {
			m.resume(ctx, key, cs, w)
		}
		if m.phase(key) == v1alpha1.PhaseRunning {
			m.migrationDone(key)
		}
	case v1alpha1.WorkloadExported:
		if phase == v1alpha1.PhaseRunning {
			m.suspend(ctx, key, cs)
			phase = m.phase(key)
		}
		if phase == v1alpha1.PhaseSuspended {
			m.park(ctx, key, cs, w)
			phase = m.phase(key)
		}
		if phase == v1alpha1.PhaseDisk && m.message(key) == "" {
			m.export(ctx, key, cs)
		}
	}
	// A change that failed and left the workload in a stable phase other than
	// the desired one is not retried until the spec changes.
	switch p := m.phase(key); p {
	case v1alpha1.PhaseRunning, v1alpha1.PhaseSuspended, v1alpha1.PhaseDisk, v1alpha1.PhaseExported:
		if p != desiredPhase(desired) && m.message(key) != "" {
			m.mu.Lock()
			m.refused[key] = refusal{w.Generation, desired}
			m.mu.Unlock()
		}
	}
	return m.writeStatus(ctx, key, cs)
}

// refusal identifies the spec of a state change that failed.
type refusal struct {
	generation int64
	state      v1alpha1.WorkloadState
}

// desiredPhase is the phase a workload settles in for a desired state.
func desiredPhase(s v1alpha1.WorkloadState) v1alpha1.WorkloadPhase {
	switch s {
	case v1alpha1.WorkloadSuspended:
		return v1alpha1.PhaseSuspended
	case v1alpha1.WorkloadDisk:
		return v1alpha1.PhaseDisk
	case v1alpha1.WorkloadExported:
		return v1alpha1.PhaseExported
	}
	return v1alpha1.PhaseRunning
}

func (m *Manager) message(key podKey) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.messages[key]
}

func (m *Manager) setImage(key podKey, name string) {
	m.mu.Lock()
	m.images[key] = name
	m.mu.Unlock()
}

func (m *Manager) phase(key podKey) v1alpha1.WorkloadPhase {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p, ok := m.phases[key]; ok {
		return p
	}
	return v1alpha1.PhasePending
}

func (m *Manager) setPhase(key podKey, phase v1alpha1.WorkloadPhase, message string) {
	m.mu.Lock()
	m.phases[key] = phase
	m.messages[key] = message
	m.mu.Unlock()
}

// suspendRounds is how often suspend looks for processes that began to use
// CUDA while it suspended the others.
const suspendRounds = 5

// releaseWait is how long the driver may take to stop listing a checkpointed
// process as a user of its GPUs.
var releaseWait = 5 * time.Second

// undoTimeout bounds undoing a failed suspend. It has its own time, because
// the suspend may have failed for running out of it, or because the agent
// stops.
const undoTimeout = 2 * time.Minute

// suspend locks every CUDA process of the pod, moves their GPU memory into
// host memory and releases the GPUs once the driver confirms that no process
// of the pod uses them any more. On failure the processes continue.
func (m *Manager) suspend(ctx context.Context, key podKey, cs []*container) {
	start := m.now()
	m.setPhase(key, v1alpha1.PhaseSuspending, "")
	_ = m.writeStatus(ctx, key, cs)

	var locked, done []int
	undo := func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), undoTimeout)
		defer cancel()
		var errs error
		for _, pid := range done {
			if st, err := m.Tool.State(ctx, pid); err == nil && st != checkpoint.StateCheckpointed {
				continue
			}
			if err := m.Tool.Restore(ctx, pid, nil); err != nil {
				errs = errors.Join(errs, fmt.Errorf("restoring process %d: %w", pid, err))
			}
		}
		for _, pid := range locked {
			if err := m.Tool.Unlock(ctx, pid); err != nil {
				errs = errors.Join(errs, fmt.Errorf("unlocking process %d: %w", pid, err))
			}
		}
		return errs
	}

	total := 0
	for round := 0; ; round++ {
		var lock, park []int
		suspended := 0
		for _, c := range cs {
			p, err := m.observe(ctx, c, nil)
			if err == nil && len(p.bad) > 0 {
				err = fmt.Errorf("a process of %s cannot be suspended: %w", c.Name, p.why)
			}
			if err == nil {
				err = m.checkJob(c, p.running)
			}
			if err != nil {
				m.failSuspend(ctx, key, cs, err, undo())
				return
			}
			lock = append(lock, p.running...)
			park = append(append(park, p.running...), p.locked...)
			suspended += len(p.checkpointed)
		}
		if len(park) == 0 {
			if suspended == 0 {
				m.failSuspend(ctx, key, cs, errNoProcess, nil)
				return
			}
			total = suspended
			break
		}
		if round == suspendRounds {
			m.failSuspend(ctx, key, cs, errors.New("the workload keeps starting processes that use CUDA"), undo())
			return
		}
		if round == 0 {
			if err := m.makeRoomInRAM(ctx, key, cs); err != nil {
				m.failSuspend(ctx, key, cs, err, nil)
				return
			}
		}
		// A process found locked was left behind by an interrupted suspend.
		for _, pid := range park {
			if !slices.Contains(lock, pid) && !slices.Contains(locked, pid) {
				locked = append(locked, pid)
			}
		}
		for _, pid := range lock {
			if err := m.Tool.Lock(ctx, pid); err != nil {
				if errors.Is(err, checkpoint.ErrStateUnknown) {
					locked = append(locked, pid)
				}
				m.failSuspend(ctx, key, cs, fmt.Errorf("locking process %d: %w", pid, err), undo())
				return
			}
			locked = append(locked, pid)
		}
		for _, pid := range park {
			// A process that failed halfway may be checkpointed or locked.
			done = append(done, pid)
			if err := m.Tool.Checkpoint(ctx, pid); err != nil {
				m.failSuspend(ctx, key, cs, fmt.Errorf("checkpointing process %d: %w", pid, err), undo())
				return
			}
		}
	}
	if err := m.gpusLeft(ctx, cs); err != nil {
		m.failSuspend(ctx, key, cs, err, undo())
		return
	}

	for _, c := range cs {
		m.Leases.Release(c.ID)
		m.mu.Lock()
		c.Leased = nil
		m.mu.Unlock()
	}
	d := m.now().Sub(start)
	m.setPhase(key, v1alpha1.PhaseSuspended, "")
	m.setDuration(key, "suspend", d)
	m.mu.Lock()
	m.suspended[key] = m.now()
	m.mu.Unlock()
	m.Log.Info("workload suspended", "pod", key.String(), "processes", total, "seconds", seconds(d))
	m.changed()
}

// gpusLeft waits until the driver lists no process of the containers as a
// user of a GPU. A process that uses a GPU without CUDA, for example through
// Vulkan, cannot be suspended.
func (m *Manager) gpusLeft(ctx context.Context, cs []*container) error {
	if m.GPUUsers == nil {
		return nil
	}
	deadline := time.Now().Add(releaseWait)
	for {
		users, err := m.GPUUsers()
		if err != nil {
			return fmt.Errorf("checking that the GPUs are free: %w", err)
		}
		err = nil
		for _, c := range cs {
			pids, perr := m.Procs.ContainerPIDs(c.ID)
			if perr != nil {
				return fmt.Errorf("finding the processes of %s: %w", c.Name, perr)
			}
			for _, pid := range pids {
				if gpus := users[pid]; len(gpus) > 0 {
					err = fmt.Errorf("process %d of %s still uses GPU %s; only processes that use it through CUDA can be suspended", pid, c.Name, shortList(gpus))
				}
			}
		}
		if err == nil || !time.Now().Before(deadline) || ctx.Err() != nil {
			return err
		}
		sleep(ctx, 100*time.Millisecond)
	}
}

// failSuspend reports a failed suspend. The workload keeps running if its
// processes could be restored and unlocked; otherwise it is Failed and keeps
// its GPUs.
func (m *Manager) failSuspend(ctx context.Context, key podKey, cs []*container, err, undoErr error) {
	if undoErr != nil {
		m.setPhase(key, v1alpha1.PhaseFailed, fmt.Sprintf("suspend failed: %v; the processes could not be resumed: %v; delete the pod", err, undoErr))
		m.Log.Error("suspending a workload failed, its processes are stuck", "pod", key.String(), "error", err, "undo", undoErr)
	} else {
		m.setPhase(key, v1alpha1.PhaseRunning, "suspend failed: "+err.Error())
		m.Log.Warn("suspending a workload failed", "pod", key.String(), "error", err)
	}
	_ = m.writeStatus(ctx, key, cs)
}

// move is where a container goes on a resume.
type move struct {
	target    []string          // the leased GPUs
	next      []string          // the physical GPUs behind the visible ones
	deviceMap map[string]string // nil keeps the GPUs
}

// plan computes how the GPUs of a container move for its leases.
func (m *Manager) plan(c *container, target []string) (move, error) {
	m.mu.Lock()
	physical := slices.Clone(c.Physical)
	m.mu.Unlock()
	mv := move{target: target, next: physical}
	if c.Isolation != v1alpha1.IsolationMigratable {
		return mv, nil
	}
	remap := lease.Remap
	if c.Devices != nil {
		remap = lease.RemapTo
	}
	var err error
	mv.next, mv.deviceMap, err = remap(physical, target)
	return mv, err
}

// errNothingSuspended reports a resume that found no suspended process.
var errNothingSuspended = errors.New("no suspended CUDA process found")

// bringUp restores every checkpointed process of the containers onto their
// GPUs and unlocks them. It also completes a resume that was interrupted.
// touched reports whether a process may be on the GPUs: then they must not go
// to anyone else, whatever the error.
func (m *Manager) bringUp(ctx context.Context, cs []*container, moves map[string]move) (touched bool, err error) {
	type step struct {
		c   *container
		pid int
	}
	var restore []step
	var unlock []int
	running := 0
	for _, c := range cs {
		p, err := m.observe(ctx, c, nil)
		if err != nil {
			return touched, err
		}
		if len(p.bad) > 0 {
			// While another call of the driver hangs, it tells no state.
			return !errors.Is(p.why, checkpoint.ErrStateUnknown), p.why
		}
		for _, pid := range p.checkpointed {
			restore = append(restore, step{c, pid})
		}
		unlock = append(unlock, p.locked...)
		running += len(p.running)
	}
	if len(restore)+len(unlock)+running == 0 {
		return false, errNothingSuspended
	}
	arrive := func() {
		touched = true
		m.mu.Lock()
		for _, c := range cs {
			if mv, ok := moves[c.ID]; ok {
				c.Physical, c.Leased = slices.Clone(mv.next), slices.Clone(mv.target)
			}
		}
		m.mu.Unlock()
	}
	if len(unlock)+running > 0 {
		arrive()
	}
	for _, s := range restore {
		if err := m.Tool.Restore(ctx, s.pid, moves[s.c.ID].deviceMap); err != nil {
			// Only the driver knows whether the process is on the GPU now.
			if errors.Is(err, checkpoint.ErrStateUnknown) {
				arrive()
			} else if !errors.Is(err, checkpoint.ErrBusy) { // busy: not even started
				if st, serr := m.Tool.State(context.WithoutCancel(ctx), s.pid); serr != nil || st != checkpoint.StateCheckpointed {
					arrive()
				}
			}
			return touched, fmt.Errorf("restoring process %d: %w", s.pid, err)
		}
		arrive()
		unlock = append(unlock, s.pid)
	}
	for _, pid := range unlock {
		if uerr := m.Tool.Unlock(ctx, pid); uerr != nil {
			err = errors.Join(err, fmt.Errorf("unlocking process %d: %w", pid, uerr))
		}
	}
	return touched, err
}

// resume leases GPUs for every container and restores the processes onto
// them. A strict workload resumes only on its own GPUs; a migratable one
// prefers them and otherwise takes free pool GPUs of the same chip.
//
// The status names the new GPUs before the first process moves, so that the
// agent finds them after a crash. Once a process may be on them, they stay
// leased until the container ends, also if the resume fails.
func (m *Manager) resume(ctx context.Context, key podKey, cs []*container, w *v1alpha1.GPUWorkload) {
	start := m.now()
	chips := map[string]string{}
	for _, g := range m.Leases.Pool() {
		chips[g.UUID] = g.Chip
	}

	moves := map[string]move{}
	abort := func(phase v1alpha1.WorkloadPhase, message string) {
		for _, c := range cs {
			m.Leases.Release(c.ID)
			m.mu.Lock()
			c.Leased = nil
			m.mu.Unlock()
		}
		if phase == v1alpha1.PhaseWaiting && m.phase(key) != phase {
			m.Log.Info("workload waits", "pod", key.String(), "reason", message)
		}
		m.setPhase(key, phase, message)
	}
	for _, c := range cs {
		m.mu.Lock()
		prefer := slices.Clone(c.Physical[:min(c.Count, len(c.Physical))])
		m.mu.Unlock()
		if len(prefer) != c.Count || c.Count == 0 {
			abort(v1alpha1.PhaseFailed, fmt.Sprintf("the GPUs of container %s are not known; delete the pod", c.Name))
			return
		}
		allowed := slices.Clone(prefer)
		if c.Isolation == v1alpha1.IsolationMigratable {
			chip := chips[prefer[0]]
			candidates := c.Visible
			if len(c.Devices) > 0 {
				candidates, chip = c.Devices, chips[c.Devices[0]]
			}
			allowed = []string{}
			for _, g := range candidates {
				if ch, inPool := chips[g]; inPool && (chip == "" || ch == chip) {
					allowed = append(allowed, g)
				}
			}
		}
		got, err := m.Leases.Acquire(m.holder(c), c.Count, allowed, prefer)
		if err != nil {
			msg := fmt.Sprintf("waiting for %d free GPU(s) for container %s", c.Count, c.Name)
			if c.Isolation == v1alpha1.IsolationStrict {
				msg = fmt.Sprintf("waiting for its GPU(s) %s, isolation strict", shortList(prefer))
			}
			abort(v1alpha1.PhaseWaiting, msg)
			return
		}
		mv, err := m.plan(c, got)
		if err != nil {
			abort(v1alpha1.PhaseSuspended, "resume failed: "+err.Error())
			return
		}
		moves[c.ID] = mv
	}

	// From here on the workload counts as continued by this pod.
	if err := m.startMigrated(ctx, key, cs, w); err != nil {
		abort(v1alpha1.PhaseWaiting, "waiting to continue the exported workload: "+err.Error())
		return
	}
	m.mu.Lock()
	for _, c := range cs {
		c.Leased = slices.Clone(moves[c.ID].target)
	}
	m.mu.Unlock()
	m.setPhase(key, v1alpha1.PhaseResuming, "")
	if err := m.writeStatus(ctx, key, cs); err != nil {
		abort(v1alpha1.PhaseWaiting, "waiting to record the GPUs of the workload: "+err.Error())
		return
	}

	touched, err := m.bringUp(ctx, cs, moves)
	if err != nil {
		switch {
		case !touched && (errors.Is(err, checkpoint.ErrBusy) || errors.Is(err, checkpoint.ErrStateUnknown)):
			abort(v1alpha1.PhaseWaiting, "waiting for the GPU driver: "+err.Error())
		case !touched:
			abort(v1alpha1.PhaseSuspended, "resume failed: "+err.Error())
		default:
			m.setPhase(key, v1alpha1.PhaseFailed, "resume failed: "+err.Error()+"; the workload keeps its GPUs until the pod is deleted")
		}
		m.Log.Error("resuming a workload failed", "pod", key.String(), "onGPUs", touched, "error", err)
		return
	}
	d := m.now().Sub(start)
	m.setPhase(key, v1alpha1.PhaseRunning, "")
	m.setDuration(key, "resume", d)
	m.mu.Lock()
	delete(m.suspended, key)
	m.mu.Unlock()
	var gpus []string
	for _, c := range cs {
		gpus = append(gpus, moves[c.ID].target...)
	}
	m.Log.Info("workload resumed", "pod", key.String(), "gpus", gpus, "seconds", seconds(d))
	m.changed()
}

func seconds(d time.Duration) string { return strconv.FormatFloat(d.Seconds(), 'f', 2, 64) }

// durations are kept per workload until the next status write.
func (m *Manager) setDuration(key podKey, kind string, d time.Duration) {
	i := slices.Index([]string{"suspend", "resume", "park", "restore"}, kind)
	m.mu.Lock()
	if m.durations == nil {
		m.durations = map[podKey][4]string{}
	}
	cur := m.durations[key]
	cur[i] = seconds(d)
	m.durations[key] = cur
	m.mu.Unlock()
}

func (m *Manager) getWorkload(ctx context.Context, key podKey) (*v1alpha1.GPUWorkload, error) {
	w := &v1alpha1.GPUWorkload{}
	err := m.Client.Get(ctx, key.named(), w)
	return w, err
}

// ensureWorkload returns the GPUWorkload of a pod and creates it if needed.
// The pod owns it, so it is deleted together with the pod. A GPUWorkload left
// over from an earlier pod of the same name is replaced.
func (m *Manager) ensureWorkload(ctx context.Context, key podKey, uid types.UID) (*v1alpha1.GPUWorkload, error) {
	w, err := m.getWorkload(ctx, key)
	if err == nil {
		if uid == "" || ownedBy(w, uid) {
			return w, nil
		}
		if err := m.Client.Delete(ctx, w); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("deleting the GPUWorkload of an earlier pod %s/%s: %w", key.Namespace, key.Name, err)
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	w = &v1alpha1.GPUWorkload{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace,
			Name:      key.Name,
			Labels:    map[string]string{LabelNode: m.NodeName},
		},
		Spec: v1alpha1.GPUWorkloadSpec{State: m.initialState(key)},
	}
	if uid != "" {
		w.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: key.Name, UID: uid}}
	}
	if err := m.Client.Create(ctx, w); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return m.getWorkload(ctx, key)
		}
		return nil, fmt.Errorf("creating the GPUWorkload %s/%s: %w", key.Namespace, key.Name, err)
	}
	m.Log.Info("GPUWorkload created", "workload", key.Namespace+"/"+key.Name)
	return w, nil
}

func ownedBy(w *v1alpha1.GPUWorkload, uid types.UID) bool {
	for _, o := range w.OwnerReferences {
		if o.UID == uid {
			return true
		}
	}
	return false
}

// writeStatus writes the phase and the leases of a workload, if they changed.
func (m *Manager) writeStatus(ctx context.Context, key podKey, cs []*container) error {
	m.mu.Lock()
	phase := m.phases[key]
	message := m.messages[key]
	durations := m.durations[key]
	image := m.images[key]
	export, exportSet := m.exports[key]
	mg, migrated := m.migrated[key]
	containers := make([]v1alpha1.ContainerLease, 0, len(cs))
	isolation := v1alpha1.IsolationStrict
	for _, c := range cs {
		isolation = c.Isolation
		containers = append(containers, v1alpha1.ContainerLease{
			Name: c.Name, ContainerID: c.ID, GPUCount: int32(c.Count),
			VisibleGPUs: slices.Clone(c.Visible), PhysicalGPUs: slices.Clone(c.Physical), LeasedGPUs: slices.Clone(c.Leased),
		})
	}
	m.mu.Unlock()

	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		w, err := m.getWorkload(ctx, key)
		if err != nil {
			return client.IgnoreNotFound(err)
		}
		if key.UID != "" && len(w.OwnerReferences) > 0 && !ownedBy(w, key.UID) {
			return nil // the GPUWorkload of another pod of this name
		}
		next := w.Status.DeepCopy()
		if next.Phase != phase {
			now := metav1.NewTime(m.now())
			next.LastTransitionTime = &now
		}
		next.Phase = phase
		next.Message = message
		next.NodeName = m.NodeName
		next.Isolation = isolation
		next.Containers = containers
		if durations[0] != "" {
			next.LastSuspendSeconds = durations[0]
		}
		if durations[1] != "" {
			next.LastResumeSeconds = durations[1]
		}
		if durations[2] != "" {
			next.LastParkSeconds = durations[2]
		}
		if durations[3] != "" {
			next.LastRestoreSeconds = durations[3]
		}
		if image != "" {
			next.Image = image
		}
		if exportSet {
			next.Export = export.DeepCopy()
		}
		if next.Export != nil && phase == v1alpha1.PhaseExported {
			next.Export.TakenBy = m.takenBy(ctx, key, key.UID)
		}
		if migrated {
			next.MigratedFrom = mg.source
		}
		if equality.Semantic.DeepEqual(&w.Status, next) {
			return nil
		}
		readyChanged := (w.Status.Phase == v1alpha1.PhaseRunning) != (next.Phase == v1alpha1.PhaseRunning)
		w.Status = *next
		if err := m.Client.Status().Update(ctx, w); err != nil {
			return err
		}
		if readyChanged {
			m.setReady(ctx, key, key.UID, next.Phase == v1alpha1.PhaseRunning)
		}
		return nil
	})
}

// initialState is the desired state of a new GPUWorkload: a standby pod
// restored from an image stays suspended.
func (m *Manager) initialState(key podKey) v1alpha1.WorkloadState {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.initial[key]; ok {
		return s
	}
	return v1alpha1.WorkloadRunning
}

// ConditionGPUReady is the pod condition the node agent sets to True while
// the workload runs on its GPUs. Pods list it in spec.readinessGates to stay
// unready while they are suspended, on disk or still resuming after a restore.
const ConditionGPUReady corev1.PodConditionType = "kybernate.io/gpu-ready"

func (m *Manager) setReady(ctx context.Context, key podKey, uid types.UID, ready bool) {
	pod, err := m.getPod(ctx, key.Namespace, key.Name, uid)
	if err != nil {
		return
	}
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	base := pod.DeepCopy()
	found := false
	for i, c := range pod.Status.Conditions {
		if c.Type == ConditionGPUReady {
			found = true
			if c.Status == status {
				return
			}
			pod.Status.Conditions[i].Status = status
			pod.Status.Conditions[i].LastTransitionTime = metav1.NewTime(m.now())
		}
	}
	if !found {
		pod.Status.Conditions = append(pod.Status.Conditions, corev1.PodCondition{Type: ConditionGPUReady, Status: status, LastTransitionTime: metav1.NewTime(m.now())})
	}
	if err := m.Client.Status().Patch(ctx, pod, client.StrategicMergeFrom(base)); err != nil {
		m.Log.Warn("setting the pod condition failed", "pod", key.Namespace+"/"+key.Name, "condition", ConditionGPUReady, "error", err)
	}
}

// restoredFromImage reports whether the workload's containers were created
// from an image of another pod.
func (m *Manager) restoredFromImage(cs []*container) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, c := range cs {
		if c.Devices != nil {
			return true
		}
	}
	return false
}

// processesBack reports whether every container has a suspended CUDA
// process again after CRIU restored it.
func (m *Manager) processesBack(ctx context.Context, cs []*container) bool {
	for _, c := range cs {
		pids, err := m.Procs.ContainerPIDs(c.ID)
		if err != nil {
			return false
		}
		back := false
		for _, pid := range pids {
			if st, err := m.Tool.State(ctx, pid); err == nil && st == checkpoint.StateCheckpointed {
				back = true
				break
			}
		}
		if !back {
			return false
		}
	}
	return true
}
