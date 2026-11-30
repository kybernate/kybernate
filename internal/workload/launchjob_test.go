package workload

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/containerd/nri/pkg/api"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
)

// envProcs adds job membership and environments to fakeProcs.
type envProcs struct {
	fakeProcs
	env map[int]map[string]string
	job map[int]bool
}

func (p envProcs) Environ(pid int) (map[string]string, error) { return p.env[pid], nil }
func (p envProcs) InCheckpointJob(pid int) (bool, error)      { return p.job[pid], nil }

func (e *env) create(name string, gpus int64, annotations map[string]string, args ...string) *api.ContainerAdjustment {
	e.t.Helper()
	pod := e.pod(name, gpus, "")
	if annotations != nil {
		pod.Annotations = annotations
		if err := e.c.Update(context.Background(), pod); err != nil {
			e.t.Fatal(err)
		}
	}
	adj, _, err := e.m.CreateContainer(context.Background(),
		&api.PodSandbox{Namespace: pod.Namespace, Name: pod.Name, Uid: string(pod.UID), RuntimeHandler: e.handler()},
		&api.Container{Id: "ctr-" + name + "-main", Name: "main", Args: args})
	if err != nil {
		e.t.Fatal(err)
	}
	return adj
}

func TestMultiGPUContainersAreLaunchedAsJob(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b", "GPU-c", "GPU-d", "GPU-e", "GPU-f", "GPU-g", "GPU-h")
	e.m.LaunchJob = "/usr/local/bin/cuda-checkpoint"

	adj := e.create("tp2", 2, nil, "vllm", "serve", "model")
	if want := []string{LaunchJobPath, "--launch-job", "vllm", "serve", "model"}; !slices.Equal(adj.GetArgs(), want) {
		t.Fatalf("args = %v, want %v", adj.GetArgs(), want)
	}
	e.m.Launcher = "/usr/local/bin/kybernate-launch"
	adj2 := e.create("tp2-launcher", 2, nil, "vllm", "serve")
	if want := []string{LaunchJobPath, "--launch-job", LauncherPath, "vllm", "serve"}; !slices.Equal(adj2.GetArgs(), want) || len(adj2.GetMounts()) != 2 {
		t.Fatalf("with the launcher: args %v mounts %v", adj2.GetArgs(), adj2.GetMounts())
	}
	e.m.Launcher = ""
	if m := adj.GetMounts(); len(m) != 1 || m[0].GetSource() != e.m.LaunchJob || m[0].GetDestination() != LaunchJobPath || !slices.Contains(m[0].GetOptions(), "ro") {
		t.Fatalf("mounts = %v", m)
	}
	if adj.GetAnnotations()[AnnotationLaunchedAsJob] != "true" {
		t.Fatalf("annotations = %v", adj.GetAnnotations())
	}

	if adj := e.create("single", 1, nil, "vllm", "serve"); len(adj.GetArgs()) != 0 || len(adj.GetMounts()) != 0 {
		t.Fatalf("a single-GPU container must keep its command: %v", adj.GetArgs())
	}
	if adj := e.create("forced", 1, map[string]string{AnnotationLaunchJob: "true"}, "python", "train.py"); adj.GetArgs()[0] != LaunchJobPath {
		t.Fatalf("annotation true: args = %v", adj.GetArgs())
	}
	if adj := e.create("off", 2, map[string]string{AnnotationLaunchJob: "false"}, "vllm", "serve"); len(adj.GetArgs()) != 0 {
		t.Fatalf("annotation false: args = %v", adj.GetArgs())
	}
}

func TestLaunchJobCanBeDisabled(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	if adj := e.create("tp2", 2, nil, "vllm", "serve"); len(adj.GetArgs()) != 0 {
		t.Fatalf("without LaunchJob the command must stay: %v", adj.GetArgs())
	}
}

func TestAlreadyLaunchedJobIsNotWrappedTwice(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	e.m.LaunchJob = "/usr/local/bin/cuda-checkpoint"
	if adj := e.create("tp2", 2, nil, "/opt/cuda-checkpoint", "--launch-job", "vllm"); len(adj.GetArgs()) != 0 {
		t.Fatalf("args = %v", adj.GetArgs())
	}
}

func TestSuspendRefusesPeerToPeerRanksWithoutJob(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	procs := envProcs{fakeProcs: e.procs, env: map[int]map[string]string{10: {}, 11: {}}, job: map[int]bool{}}
	e.m.Procs = procs
	e.m.SetPeerToPeer(map[string][]string{"GPU-a": {"GPU-b"}, "GPU-b": {"GPU-a"}})
	pod := e.pod("tp2", 2, "")
	if _, err := e.start(pod, "main", 10, 11); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())

	e.setState("tp2", v1alpha1.WorkloadSuspended)
	w := e.workload("tp2")
	if w.Status.Phase != v1alpha1.PhaseRunning || !strings.Contains(w.Status.Message, "--launch-job") {
		t.Fatalf("suspend must be refused: %+v", w.Status)
	}
	if len(e.tool.calls) != 0 {
		t.Fatalf("no process may be locked: %v", e.tool.calls)
	}

	// Launched as a job: the suspend goes ahead.
	procs.job[10], procs.job[11] = true, true
	e.setState("tp2", v1alpha1.WorkloadRunning)
	e.setState("tp2", v1alpha1.WorkloadSuspended)
	if w := e.workload("tp2"); w.Status.Phase != v1alpha1.PhaseSuspended || e.tool.state[10] != checkpoint.StateCheckpointed {
		t.Fatalf("suspend as a job: %+v", w.Status)
	}
}

func TestSuspendAllowsRanksWithoutPeerToPeer(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	e.m.Procs = envProcs{fakeProcs: e.procs, env: map[int]map[string]string{10: {}, 11: {}}}
	e.m.SetPeerToPeer(map[string][]string{}) // GPUs behind the CPU without P2P
	pod := e.pod("tp2", 2, "")
	if _, err := e.start(pod, "main", 10, 11); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("tp2", v1alpha1.WorkloadSuspended)
	if w := e.workload("tp2"); w.Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("without P2P no job is needed: %+v", w.Status)
	}
}

func TestSuspendAllowsDisabledPeerToPeer(t *testing.T) {
	e := newEnv(t, "GPU-a", "GPU-b")
	off := map[string]string{"NCCL_P2P_DISABLE": "1"}
	e.m.Procs = envProcs{fakeProcs: e.procs, env: map[int]map[string]string{10: off, 11: off}}
	e.m.SetPeerToPeer(map[string][]string{"GPU-a": {"GPU-b"}, "GPU-b": {"GPU-a"}})
	pod := e.pod("tp2", 2, "")
	if _, err := e.start(pod, "main", 10, 11); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("tp2", v1alpha1.WorkloadSuspended)
	if w := e.workload("tp2"); w.Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("with NCCL_P2P_DISABLE=1 no job is needed: %+v", w.Status)
	}
}
