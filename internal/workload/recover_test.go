package workload

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/lease"
)

// hookTool runs hooks before the steps of fakeTool.
type hookTool struct {
	*fakeTool
	onRestore    func(pid int) error
	onCheckpoint func(ctx context.Context, pid int) error
	onState      func(pid int) error
}

func (h *hookTool) State(ctx context.Context, pid int) (string, error) {
	if h.onState != nil {
		if err := h.onState(pid); err != nil {
			return "", err
		}
	}
	return h.fakeTool.State(ctx, pid)
}

func (h *hookTool) Restore(ctx context.Context, pid int, m map[string]string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if h.onRestore != nil {
		if err := h.onRestore(pid); err != nil {
			return err
		}
	}
	return h.fakeTool.Restore(ctx, pid, m)
}

func (h *hookTool) Unlock(ctx context.Context, pid int) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return h.fakeTool.Unlock(ctx, pid)
}

func (h *hookTool) Checkpoint(ctx context.Context, pid int) error {
	if h.onCheckpoint != nil {
		if err := h.onCheckpoint(ctx, pid); err != nil {
			return err
		}
	}
	return h.fakeTool.Checkpoint(ctx, pid)
}

func (e *env) hooks() *hookTool {
	h := &hookTool{fakeTool: e.tool}
	e.m.Tool = h
	return h
}

func (e *env) mustStart(pod *corev1.Pod, pids ...int) *api.ContainerAdjustment {
	e.t.Helper()
	adj, err := e.start(pod, "main", pids...)
	if err != nil {
		e.t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	return adj
}

// restart replaces the manager like a new agent on the same node.
func (e *env) restart() {
	leases := lease.NewManager()
	leases.SetPool(e.m.Leases.Pool())
	e.m = &Manager{Client: e.c, NodeName: e.m.NodeName, Leases: leases, Tool: e.tool, Procs: e.procs, Log: e.m.Log,
		Parker: e.m.Parker, ImageDir: e.m.ImageDir, Registry: e.m.Registry, Profile: e.m.Profile, GPUUsers: e.m.GPUUsers}
}

// connect lists the main containers of pods to the manager, as containerd
// does when the NRI plugin connects.
func (e *env) connect(adjs map[*corev1.Pod]*api.ContainerAdjustment) {
	e.t.Helper()
	var sbs []*api.PodSandbox
	var cs []*api.Container
	for pod, adj := range adjs {
		sbs = append(sbs, &api.PodSandbox{Id: "sb-" + pod.Name, Namespace: pod.Namespace, Name: pod.Name, Uid: string(pod.UID),
			RuntimeHandler: e.handler(), Annotations: pod.Annotations})
		cs = append(cs, &api.Container{Id: "ctr-" + pod.Name + "-main", PodSandboxId: "sb-" + pod.Name, Name: "main",
			Annotations: adj.GetAnnotations(), State: api.ContainerState_CONTAINER_RUNNING})
	}
	if _, err := e.m.Synchronize(context.Background(), sbs, cs); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) setStatus(name string, st v1alpha1.GPUWorkloadStatus) {
	e.t.Helper()
	w := e.workload(name)
	w.Status = st
	if err := e.c.Status().Update(context.Background(), w); err != nil {
		e.t.Fatal(err)
	}
}

func TestAPartlyFailedResumeKeepsItsGPUs(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	h := e.hooks()
	e.mustStart(e.pod("tp", 2, ""), 10, 11)
	e.setState("tp", v1alpha1.WorkloadSuspended)
	h.onRestore = func(pid int) error {
		if pid == 11 {
			return errors.New("out of memory")
		}
		return nil
	}
	e.setState("tp", v1alpha1.WorkloadRunning)
	w := e.workload("tp")
	if w.Status.Phase != v1alpha1.PhaseFailed || !strings.Contains(w.Status.Message, "process 11") || len(w.Status.Containers[0].LeasedGPUs) != 2 {
		t.Fatalf("status %+v", w.Status)
	}
	if _, err := e.start(e.pod("other", 2, ""), "main", 20); err == nil {
		t.Fatal("the GPUs were leased again while process 10 is on them")
	}
}

func TestAResumeThatNeverReachedTheGPUFreesIt(t *testing.T) {
	e := newEnv(t, "GPU-a")
	h := e.hooks()
	e.mustStart(e.pod("m", 1, ""), 10)
	e.setState("m", v1alpha1.WorkloadSuspended)
	h.onRestore = func(int) error { return errors.New("out of memory") }
	e.setState("m", v1alpha1.WorkloadRunning)
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseSuspended || len(e.m.Leases.Free()) != 1 {
		t.Fatalf("status %+v, free %v", w.Status, e.m.Leases.Free())
	}
}

func TestAnUnknownStateKeepsTheGPU(t *testing.T) {
	e := newEnv(t, "GPU-a")
	h := e.hooks()
	e.mustStart(e.pod("m", 1, ""), 10)
	e.setState("m", v1alpha1.WorkloadSuspended)
	h.onRestore = func(int) error { return checkpoint.ErrStateUnknown }
	e.setState("m", v1alpha1.WorkloadRunning)
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseFailed || len(e.m.Leases.Free()) != 0 {
		t.Fatalf("status %+v, free %v", w.Status, e.m.Leases.Free())
	}
}

func TestABusyDriverOnlyDelaysAResume(t *testing.T) {
	e := newEnv(t, "GPU-a")
	h := e.hooks()
	e.mustStart(e.pod("m", 1, ""), 10)
	e.setState("m", v1alpha1.WorkloadSuspended)
	h.onRestore = func(int) error { return checkpoint.ErrBusy }
	e.setState("m", v1alpha1.WorkloadRunning)
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseWaiting || len(e.m.Leases.Free()) != 1 {
		t.Fatalf("status %+v, free %v", w.Status, e.m.Leases.Free())
	}
	h.onRestore = nil
	e.m.ReconcileAll(context.Background())
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("status %+v", w.Status)
	}
}

// failingStatus refuses status updates while fail is set.
type failingStatus struct {
	client.Client
	fail bool
}

func (f *failingStatus) Status() client.SubResourceWriter {
	if f.fail {
		return refusingWriter{f.Client.Status()}
	}
	return f.Client.Status()
}

type refusingWriter struct{ client.SubResourceWriter }

func (refusingWriter) Update(context.Context, client.Object, ...client.SubResourceUpdateOption) error {
	return errors.New("the API server is away")
}

func TestAResumeNeedsItsGPUsOnRecord(t *testing.T) {
	e := newEnv(t, "GPU-a")
	e.mustStart(e.pod("m", 1, "migratable"), 10)
	e.setState("m", v1alpha1.WorkloadSuspended)
	c := &failingStatus{Client: e.c, fail: true}
	e.m.Client = c
	e.setState("m", v1alpha1.WorkloadRunning)
	if e.tool.state[10] != checkpoint.StateCheckpointed || len(e.m.Leases.Free()) != 1 {
		t.Fatalf("resumed without a record: %v, free %v", e.tool.state, e.m.Leases.Free())
	}
	c.fail = false
	e.m.ReconcileAll(context.Background())
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("status %+v", w.Status)
	}
}

// The agent dies at every step of a resume onto another GPU.
func TestRestartDuringAResume(t *testing.T) {
	for name, state := range map[string]string{
		"before the restore": checkpoint.StateCheckpointed,
		"after the restore":  checkpoint.StateLocked,
		"after the unlock":   checkpoint.StateRunning,
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, "GPU-a", "GPU-b", "GPU-c")
			h := e.hooks()
			mig, blocker := e.pod("mig", 1, "migratable"), e.pod("blocker", 1, "")
			madj := e.mustStart(mig, 10)
			e.setState("mig", v1alpha1.WorkloadSuspended)
			badj := e.mustStart(blocker, 20) // takes GPU-a
			var crashed v1alpha1.GPUWorkloadStatus
			h.onRestore = func(int) error { crashed = *e.workload("mig").Status.DeepCopy(); return nil }
			e.setState("mig", v1alpha1.WorkloadRunning)
			target := e.workload("mig").Status.Containers[0].LeasedGPUs[0]
			if crashed.Phase != v1alpha1.PhaseResuming || !slices.Equal(crashed.Containers[0].LeasedGPUs, []string{target}) {
				t.Fatalf("status before the restore %+v", crashed)
			}

			e.tool.state[10] = state
			e.setStatus("mig", crashed)
			e.restart()
			e.connect(map[*corev1.Pod]*api.ContainerAdjustment{mig: madj, blocker: badj})
			if _, err := e.start(e.pod("early", 1, ""), "main", 30); !errors.Is(err, errUnverified) {
				t.Fatalf("a GPU was leased before the leases were known: %v", err)
			}
			e.m.ReconcileAll(context.Background())
			w := e.workload("mig")
			c := w.Status.Containers[0]
			if w.Status.Phase != v1alpha1.PhaseRunning || e.tool.state[10] != checkpoint.StateRunning {
				t.Fatalf("status %+v, process %s", w.Status, e.tool.state[10])
			}
			if state != checkpoint.StateCheckpointed && (!slices.Equal(c.LeasedGPUs, []string{target}) || c.PhysicalGPUs[0] != target) {
				t.Fatalf("the workload runs on %s, recorded %+v", target, c)
			}
			if e.m.LeaseHolders()["GPU-a"].Name != "blocker" || e.m.LeaseHolders()[c.LeasedGPUs[0]].Name != "mig" {
				t.Fatalf("holders %+v", e.m.LeaseHolders())
			}
		})
	}
}

// Some ranks were on the new GPUs, others not yet.
func TestRestartBetweenTheRanksOfAResume(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b", "GPU-c", "GPU-d")
	h := e.hooks()
	mig, blocker := e.pod("mig", 2, "migratable"), e.pod("blocker", 2, "")
	madj := e.mustStart(mig, 10, 11)
	e.setState("mig", v1alpha1.WorkloadSuspended)
	badj := e.mustStart(blocker, 20)
	var crashed v1alpha1.GPUWorkloadStatus
	h.onRestore = func(pid int) error {
		if pid == 11 {
			crashed = *e.workload("mig").Status.DeepCopy()
		}
		return nil
	}
	e.setState("mig", v1alpha1.WorkloadRunning)
	want := slices.DeleteFunc(slices.Clone(e.tool.calls), func(c string) bool { return !strings.HasPrefix(c, "restore 11") })
	e.tool.state[10], e.tool.state[11], e.tool.calls = checkpoint.StateLocked, checkpoint.StateCheckpointed, nil
	e.setStatus("mig", crashed)
	e.restart()
	e.connect(map[*corev1.Pod]*api.ContainerAdjustment{mig: madj, blocker: badj})
	e.m.ReconcileAll(context.Background())
	if e.tool.state[10] != checkpoint.StateRunning || e.tool.state[11] != checkpoint.StateRunning {
		t.Fatalf("processes %v", e.tool.state)
	}
	if !slices.Contains(e.tool.calls, want[0]) {
		t.Fatalf("rank 11 must take the same way as before (%v): %v", want, e.tool.calls)
	}
}

func TestReconnectKeepsAChangeUnderWay(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "GPU-a", "GPU-b", "GPU-c")
	h := e.hooks()
	pod := e.pod("mig", 1, "migratable")
	adj := e.mustStart(pod, 10)
	list := map[*corev1.Pod]*api.ContainerAdjustment{pod: adj}
	h.onCheckpoint = func(context.Context, int) error { e.connect(list); return nil }
	e.setState("mig", v1alpha1.WorkloadSuspended)
	if w := e.workload("mig"); w.Status.Phase != v1alpha1.PhaseSuspended || len(w.Status.Containers[0].LeasedGPUs) != 0 || len(e.m.Leases.Free()) != 3 {
		t.Fatalf("suspend %+v, free %v", w.Status, e.m.Leases.Free())
	}
	blocker := e.pod("blocker", 1, "")
	list[blocker] = e.mustStart(blocker, 20)
	h.onRestore = func(int) error { e.connect(list); return nil }
	e.setState("mig", v1alpha1.WorkloadRunning)
	e.m.ReconcileAll(ctx)
	w := e.workload("mig")
	if w.Status.Phase != v1alpha1.PhaseRunning || e.m.LeaseHolders()[w.Status.Containers[0].LeasedGPUs[0]].Name != "mig" || len(e.m.Leases.Leases()) != 2 {
		t.Fatalf("resume %+v, leases %v", w.Status, e.m.Leases.Leases())
	}
}

func TestStopDuringASuspendUndoesIt(t *testing.T) {
	e := newEnv(t, "GPU-a")
	h := e.hooks()
	e.mustStart(e.pod("s", 1, ""), 10)
	w := e.workload("s")
	w.Spec.State = v1alpha1.WorkloadSuspended
	_ = e.c.Update(context.Background(), w)
	ctx, cancel := context.WithCancel(context.Background())
	h.onCheckpoint = func(context.Context, int) error { cancel(); return context.Canceled }
	e.m.ReconcileAll(ctx)
	if e.tool.state[10] != checkpoint.StateRunning {
		t.Fatalf("the process stays %s after the agent stopped", e.tool.state[10])
	}
}

func TestRestartDuringASuspend(t *testing.T) {
	for _, tc := range []struct {
		name    string
		states  []string
		desired v1alpha1.WorkloadState
		phase   v1alpha1.WorkloadPhase
		free    int
	}{
		{"goes on", []string{checkpoint.StateCheckpointed, checkpoint.StateLocked}, v1alpha1.WorkloadSuspended, v1alpha1.PhaseSuspended, 1},
		{"was done", []string{checkpoint.StateCheckpointed, checkpoint.StateCheckpointed}, v1alpha1.WorkloadSuspended, v1alpha1.PhaseSuspended, 1},
		{"no longer wanted", []string{checkpoint.StateCheckpointed, checkpoint.StateLocked}, v1alpha1.WorkloadRunning, v1alpha1.PhaseRunning, 0},
		{"broken", []string{checkpoint.StateFailed, checkpoint.StateLocked}, v1alpha1.WorkloadSuspended, v1alpha1.PhaseFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, "GPU-a")
			pod := e.pod("s", 1, "")
			adj := e.mustStart(pod, 10, 11)
			st := e.workload("s").Status
			st.Phase = v1alpha1.PhaseSuspending
			e.setStatus("s", st)
			w := e.workload("s")
			w.Spec.State = tc.desired
			if err := e.c.Update(context.Background(), w); err != nil {
				t.Fatal(err)
			}
			e.tool.state[10], e.tool.state[11] = tc.states[0], tc.states[1]
			e.restart()
			e.connect(map[*corev1.Pod]*api.ContainerAdjustment{pod: adj})
			e.m.ReconcileAll(context.Background())
			if w := e.workload("s"); w.Status.Phase != tc.phase || len(e.m.Leases.Free()) != tc.free {
				t.Fatalf("status %+v, processes %v, free %v", w.Status, e.tool.state, e.m.Leases.Free())
			}
			if tc.phase == v1alpha1.PhaseRunning && (e.tool.state[10] != checkpoint.StateRunning || e.tool.state[11] != checkpoint.StateRunning) {
				t.Fatalf("processes %v", e.tool.state)
			}
		})
	}
}

func TestAPodDeletedByForceKeepsItsGPUWhileItRuns(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, "GPU-a")
	pod := e.pod("db-0", 1, "")
	e.mustStart(pod, 10)
	_ = e.c.Delete(ctx, pod)
	_ = e.c.Delete(ctx, e.workload("db-0"))
	e.m.ReconcileAll(ctx)

	// Its successor of the same name must wait.
	next := e.pod("tmp", 1, "")
	next.ResourceVersion, next.Name, next.UID = "", "db-0", "uid-next"
	if err := e.c.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	create := func() error {
		_, _, err := e.m.CreateContainer(ctx, &api.PodSandbox{Namespace: "ml", Name: "db-0", Uid: "uid-next", RuntimeHandler: e.handler()},
			&api.Container{Id: "ctr-next", Name: "main"})
		return err
	}
	if err := create(); err == nil {
		t.Fatal("the GPU was leased while the process of the deleted pod runs")
	}
	e.m.ReconcileAll(ctx)

	delete(e.procs, "ctr-db-0-main")
	e.m.ReconcileAll(ctx)
	if err := create(); err != nil {
		t.Fatalf("the GPU stays leased after the process ended: %v", err)
	}
	e.m.ReconcileAll(ctx)
	if w := e.workload("db-0"); w.Status.Phase != v1alpha1.PhaseRunning || w.Status.Containers[0].ContainerID != "ctr-next" {
		t.Fatalf("status %+v", w.Status)
	}
}

func TestSuspendNoticesProcessesTheDriverListsOnTheGPU(t *testing.T) {
	defer func(d time.Duration) { releaseWait = d }(releaseWait)
	releaseWait = 0
	e := newEnv(t, "GPU-a")
	e.mustStart(e.pod("m", 1, ""), 10)
	e.procs["ctr-m-main"] = []int{10, 11} // 11 uses the GPU without CUDA
	e.m.GPUUsers = func() (map[int][]string, error) { return map[int][]string{11: {"GPU-a"}}, nil }
	e.setState("m", v1alpha1.WorkloadSuspended)
	w := e.workload("m")
	if w.Status.Phase != v1alpha1.PhaseRunning || !strings.Contains(w.Status.Message, "process 11") || len(e.m.Leases.Free()) != 0 || e.tool.state[10] != checkpoint.StateRunning {
		t.Fatalf("status %+v, free %v, processes %v", w.Status, e.m.Leases.Free(), e.tool.state)
	}
}

func TestSuspendTakesProcessesThatStartMeanwhile(t *testing.T) {
	e := newEnv(t, "GPU-a")
	h := e.hooks()
	e.mustStart(e.pod("m", 1, ""), 10)
	h.onCheckpoint = func(_ context.Context, pid int) error {
		if pid == 10 {
			e.procs["ctr-m-main"] = []int{10, 11}
			e.tool.mu.Lock()
			e.tool.state[11] = checkpoint.StateRunning
			e.tool.mu.Unlock()
		}
		return nil
	}
	e.setState("m", v1alpha1.WorkloadSuspended)
	if e.workload("m").Status.Phase != v1alpha1.PhaseSuspended || e.tool.state[11] != checkpoint.StateCheckpointed {
		t.Fatalf("processes %v", e.tool.state)
	}
}

func TestASuspendedWorkloadCannotComeBackByItself(t *testing.T) {
	e := newEnv(t, "GPU-a")
	e.mustStart(e.pod("m", 1, ""), 10)
	e.setState("m", v1alpha1.WorkloadSuspended)
	// Someone starts another CUDA process in the suspended container.
	e.procs["ctr-m-main"], e.tool.state[12] = []int{10, 12}, checkpoint.StateRunning
	e.m.GPUUsers = func() (map[int][]string, error) {
		if e.tool.state[12] == checkpoint.StateRunning {
			return map[int][]string{12: {"GPU-a"}}, nil
		}
		return nil, nil
	}
	e.m.ReconcileAll(context.Background())
	if e.tool.state[12] != checkpoint.StateCheckpointed || e.workload("m").Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("processes %v, status %+v", e.tool.state, e.workload("m").Status)
	}
	// One that cannot be suspended keeps the GPU from others.
	e.procs["ctr-m-main"] = []int{10, 12, 13}
	e.m.GPUUsers = func() (map[int][]string, error) { return map[int][]string{13: {"GPU-a"}}, nil }
	e.m.ReconcileAll(context.Background())
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseFailed || len(e.m.Leases.Free()) != 0 {
		t.Fatalf("status %+v, free %v", w.Status, e.m.Leases.Free())
	}
}

// Whatever a status says, the agent neither crashes nor gives a used GPU away.
func TestRecoveryDoesNotTrustTheStatus(t *testing.T) {
	for name, forge := range map[string]func(*v1alpha1.GPUWorkloadStatus){
		"suspended": func(s *v1alpha1.GPUWorkloadStatus) { s.Phase = v1alpha1.PhaseSuspended },
		"disk":      func(s *v1alpha1.GPUWorkloadStatus) { s.Phase = v1alpha1.PhaseDisk },
		"exported":  func(s *v1alpha1.GPUWorkloadStatus) { s.Phase = v1alpha1.PhaseExported },
		"failed":    func(s *v1alpha1.GPUWorkloadStatus) { s.Phase = v1alpha1.PhaseFailed },
		"no GPUs": func(s *v1alpha1.GPUWorkloadStatus) {
			s.Phase, s.Containers[0].PhysicalGPUs = v1alpha1.PhaseSuspended, nil
		},
		"foreign GPUs": func(s *v1alpha1.GPUWorkloadStatus) {
			s.Containers[0].PhysicalGPUs, s.Containers[0].LeasedGPUs = []string{"GPU-x", "GPU-y"}, []string{"GPU-x"}
		},
		"other GPU": func(s *v1alpha1.GPUWorkloadStatus) {
			s.Containers[0].PhysicalGPUs, s.Containers[0].LeasedGPUs = []string{"GPU-b", "GPU-a"}, []string{"GPU-b"}
		},
	} {
		for _, isolation := range []string{"", "migratable"} {
			t.Run(name+isolation, func(t *testing.T) {
				e := newEnv(t, "GPU-a", "GPU-b")
				pod := e.pod("m", 1, isolation)
				adj := e.mustStart(pod, 10)
				st := e.workload("m").Status
				st.Isolation = v1alpha1.IsolationMigratable
				forge(&st)
				e.setStatus("m", st)
				e.m.GPUUsers = func() (map[int][]string, error) { return map[int][]string{10: {"GPU-a"}}, nil }
				e.restart()
				e.connect(map[*corev1.Pod]*api.ContainerAdjustment{pod: adj})
				e.m.ReconcileAll(context.Background())
				if slices.Contains(e.m.Leases.Free(), "GPU-a") {
					t.Fatalf("GPU-a is free while process 10 runs on it: %+v", e.workload("m").Status)
				}
			})
		}
	}
}

// shimParker is a shim whose containers lose their processes on disk.
type shimParker struct {
	*fakeParker
	e    *env
	busy bool
}

func (p *shimParker) Restore(ctx context.Context, id string) error {
	if p.busy {
		return errors.New("container is moving to or from disk")
	}
	p.e.procs[id] = []int{10}
	return p.fakeParker.Restore(ctx, id)
}

func TestRestartWhileAWorkloadMovesToOrFromDisk(t *testing.T) {
	for _, phase := range []v1alpha1.WorkloadPhase{v1alpha1.PhaseParking, v1alpha1.PhaseRestoring} {
		t.Run(string(phase), func(t *testing.T) {
			ctx := context.Background()
			e, fp := diskEnv(t, "GPU-a")
			p := &shimParker{fakeParker: fp, e: e, busy: true}
			e.m.Parker = p
			pod := e.pod("m", 1, "")
			adj := e.mustStart(pod, 10)
			e.setState("m", v1alpha1.WorkloadSuspended)
			st := e.workload("m").Status
			st.Phase = phase
			e.setStatus("m", st)
			delete(e.procs, "ctr-m-main")
			e.restart()
			e.connect(map[*corev1.Pod]*api.ContainerAdjustment{pod: adj})
			e.m.ReconcileAll(ctx)
			if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseParking || !e.m.Recovered() {
				t.Fatalf("while the shim is busy %+v", w.Status)
			}
			// Processes that CRIU has not brought back completely do not
			// answer the driver yet.
			e.procs["ctr-m-main"] = []int{11}
			e.m.ReconcileAll(ctx)
			if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseParking {
				t.Fatalf("while CRIU is still at it %+v", w.Status)
			}
			e.restart()
			e.connect(map[*corev1.Pod]*api.ContainerAdjustment{pod: adj})
			e.m.ReconcileAll(ctx)
			if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseParking {
				t.Fatalf("after another start while CRIU is still at it %+v", w.Status)
			}
			p.busy = false
			e.m.ReconcileAll(ctx)
			if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseSuspended {
				t.Fatalf("status %+v", w.Status)
			}
			e.setState("m", v1alpha1.WorkloadRunning)
			if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseRunning {
				t.Fatalf("status %+v", w.Status)
			}
		})
	}
}

// fullDisk fails after it wrote a part of the image.
type fullDisk struct{ *fakeParker }

func (p fullDisk) Park(ctx context.Context, id, dir string) error {
	_ = p.fakeParker.Park(ctx, id, dir)
	return errors.New("no space left on device")
}

func TestAPartialImageIsDeleted(t *testing.T) {
	ctx := context.Background()
	e, p := diskEnv(t, "GPU-a")
	e.m.Parker = fullDisk{p}
	e.mustStart(e.pod("m", 1, ""), 10)
	e.setState("m", v1alpha1.WorkloadDisk)
	if n := dirSize(e.m.ImageDir); n != 0 {
		t.Fatalf("%d bytes of a failed image stay", n)
	}
	if w := e.workload("m"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "no space left") {
		t.Fatalf("status %+v", w.Status)
	}
	// One left behind by an agent that crashed.
	dir := e.m.imageDir("ml", "gone", "main")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "pages-1.img"), make([]byte, 100), 0o600)
	e.m.PruneImages(ctx)
	if dirSize(dir) != 100 {
		t.Fatal("a fresh directory was deleted, it may still be written")
	}
	e.connect(nil)
	old := time.Now().Add(-2 * partialAge)
	_ = os.Chtimes(dir, old, old)
	e.m.PruneImages(ctx)
	if dirSize(dir) != 0 {
		t.Fatal("the partial image stays")
	}
}

func TestWaitingWorkloadsCountTowardsTheRAMBudget(t *testing.T) {
	e := newEnv(t, "GPU-a")
	e.m.Procs = memProcs{e.procs, 100}
	e.mustStart(e.pod("a", 1, ""), 10)
	e.setState("a", v1alpha1.WorkloadSuspended)
	e.mustStart(e.pod("b", 1, ""), 20)
	e.setState("a", v1alpha1.WorkloadRunning)
	if e.workload("a").Status.Phase != v1alpha1.PhaseWaiting || e.m.SuspendedMemory() != 100 {
		t.Fatalf("phase %s, memory %d", e.workload("a").Status.Phase, e.m.SuspendedMemory())
	}
}

func TestARefusalEndsWithItsPod(t *testing.T) {
	ctx := context.Background()
	e, p := diskEnv(t, "GPU-a")
	p.fail = true
	pod := e.pod("db-0", 1, "")
	e.mustStart(pod, 10)
	set := func() {
		w := e.workload("db-0")
		w.Spec.State, w.Generation = v1alpha1.WorkloadDisk, 2
		if err := e.c.Update(ctx, w); err != nil {
			t.Fatal(err)
		}
		e.m.ReconcileAll(ctx)
	}
	set()
	_, _ = e.m.StopContainer(ctx, nil, &api.Container{Id: "ctr-db-0-main"})
	_ = e.c.Delete(ctx, pod)
	_ = e.c.Delete(ctx, e.workload("db-0"))
	p.fail = false
	next := e.pod("tmp", 1, "")
	next.ResourceVersion, next.Name, next.UID = "", "db-0", types.UID("uid-next")
	if err := e.c.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	e.mustStart(next, 11)
	set()
	if w := e.workload("db-0"); w.Status.Phase != v1alpha1.PhaseDisk {
		t.Fatalf("the request of the new pod is ignored: %+v", w.Status)
	}
	for k := range e.m.phases {
		if k.UID == pod.UID {
			t.Fatal("the manager remembers a pod that is gone")
		}
	}
}
