package workload

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/registry/registrytest"
)

// mustMigrate repeats migrate until the image is fetched, as the kubelet does.
func (e *env) mustMigrate(name, source string, pids ...int) *api.ContainerAdjustment {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		adj, err := e.migrate(name, source, pids...)
		if err == nil {
			return adj
		}
		if !strings.Contains(err.Error(), "fetching") || time.Now().After(deadline) {
			e.t.Fatal(err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) deletePod(name string) {
	e.t.Helper()
	ctx := context.Background()
	id := "ctr-" + name + "-main"
	delete(e.procs, id)
	if _, err := e.m.StopContainer(ctx, nil, &api.Container{Id: id}); err != nil {
		e.t.Fatal(err)
	}
	_ = e.c.Delete(ctx, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: name}})
	_ = e.c.Delete(ctx, &v1alpha1.GPUWorkload{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: name}})
}

func migrationEnv(t *testing.T) (*env, *registrytest.Registry) {
	t.Helper()
	reg := registrytest.New()
	t.Cleanup(reg.Close)
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	return e, reg
}

// A pod that took the export and never ran the workload leaves it to the next.
func TestAnExportOutlivesAPodItNeverRanIn(t *testing.T) {
	e, reg := migrationEnv(t)
	e.mustMigrate("first", "counter", 30)
	if l := e.lease("counter"); holder(l) != "uid-first" || len(l.OwnerReferences) != 0 {
		t.Fatalf("lease %+v", l)
	}
	if _, err := e.migrate("second", "counter", 40); err == nil || !strings.Contains(err.Error(), "continued by pod ml/first") {
		t.Fatalf("take while the first pod exists: %v", err)
	}
	e.deletePod("first")
	if len(reg.Tags("kyb/workloads/ml/counter")) != 1 {
		t.Fatal("the export went with a pod it never ran in")
	}
	adj := e.mustMigrate("second", "counter", 40)
	if adj.GetAnnotations()[AnnotationRestoreFrom] == "" {
		t.Fatal("the second pod starts fresh although the export is there")
	}
	e.waitPhase("second", v1alpha1.PhaseRunning)
	l := e.lease("counter")
	if holder(l) != "uid-second" || l.Annotations[annotationStarted] == "" || len(l.OwnerReferences) != 2 {
		t.Fatalf("lease of a workload that runs %+v", l)
	}
}

// The same for a StatefulSet, whose pods keep their name.
func TestAnExportOutlivesAStatefulPodItNeverRanIn(t *testing.T) {
	ctx := context.Background()
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	create := func(uid string) (string, error) {
		pod := e.pod("tmp-"+uid, 1, "")
		pod.ResourceVersion, pod.Name, pod.UID = "", "db-0", types.UID(uid)
		pod.Annotations = map[string]string{AnnotationMigrateFrom: MigrateFromSelf}
		if err := e.c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			adj, _, err := e.m.CreateContainer(ctx, &api.PodSandbox{Namespace: "ml", Name: "db-0", Uid: uid, RuntimeHandler: e.handler()},
				&api.Container{Id: "ctr-db-0-main", Name: "main"})
			if err == nil || !strings.Contains(err.Error(), "fetching") || time.Now().After(deadline) {
				return adj.GetAnnotations()[AnnotationRestoreFrom], err
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	run := func(pid int, state string) {
		e.procs["ctr-db-0-main"], e.tool.state[pid] = []int{pid}, state
		e.waitPhase("db-0", v1alpha1.PhaseRunning)
	}
	if from, err := create("uid-a"); err != nil || from != "" {
		t.Fatalf("the first pod: %q %v", from, err)
	}
	run(10, checkpoint.StateRunning)
	e.setState("db-0", v1alpha1.WorkloadExported)
	e.waitPhase("db-0", v1alpha1.PhaseExported)
	e.deletePod("db-0")

	if from, err := create("uid-b"); err != nil || from == "" {
		t.Fatalf("the second pod: %q %v", from, err)
	}
	e.deletePod("db-0") // before it ran
	if from, err := create("uid-c"); err != nil || from == "" {
		t.Fatalf("the third pod starts fresh although the workload never ran in the second: %q %v", from, err)
	}
	run(11, checkpoint.StateCheckpointed)
	e.deletePod("db-0") // after it ran
	if from, err := create("uid-d"); err != nil || from != "" {
		t.Fatalf("the fourth pod goes back to an old state: %q %v", from, err)
	}
}

// The source stays fenced as long as it exists.
func TestTheSourceNeverRunsAgainOnceAnotherPodDid(t *testing.T) {
	e, _ := migrationEnv(t)
	e.mustMigrate("target", "counter", 30)
	e.waitPhase("target", v1alpha1.PhaseRunning)
	e.deletePod("target")
	e.setState("counter", v1alpha1.WorkloadRunning)
	if w := e.workload("counter"); w.Status.Phase != v1alpha1.PhaseExported {
		t.Fatalf("source %+v", w.Status)
	}
	// Even if someone deletes the Lease.
	if err := e.c.Delete(context.Background(), e.lease("counter")); err != nil {
		t.Fatal(err)
	}
	e.setState("counter", v1alpha1.WorkloadSuspended)
	if w := e.workload("counter"); w.Status.Phase != v1alpha1.PhaseExported || !strings.Contains(w.Status.Message, "Lease") {
		t.Fatalf("source without the Lease %+v", w.Status)
	}
}

func TestTheSourceMayTakeBackWhatNobodyRan(t *testing.T) {
	e, _ := migrationEnv(t)
	e.mustMigrate("target", "counter", 30)
	e.deletePod("target")
	e.tool.state[10] = checkpoint.StateCheckpointed
	e.setState("counter", v1alpha1.WorkloadRunning)
	e.waitPhase("counter", v1alpha1.PhaseRunning)
}

// The source took its workload back while the agent of the target was slow.
func TestATargetThatLostTheExportDoesNotRun(t *testing.T) {
	e, _ := migrationEnv(t)
	e.mustMigrate("target", "counter", 30)
	l := e.lease("counter")
	other := "uid-other"
	l.Spec.HolderIdentity = &other
	if err := e.c.Update(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.m.ReconcileAll(context.Background())
	if e.tool.state[30] != checkpoint.StateCheckpointed {
		t.Fatalf("the workload runs twice: %s", e.tool.state[30])
	}
	if w := e.workload("target"); w.Status.Phase != v1alpha1.PhaseWaiting || len(e.m.Leases.Free()) != 2 {
		t.Fatalf("target %+v, free %v", w.Status, e.m.Leases.Free())
	}
}

func TestARestartedContainerDoesNotGoBackToTheMigration(t *testing.T) {
	ctx := context.Background()
	e, _ := migrationEnv(t)
	e.mustMigrate("target", "counter", 30)
	e.waitPhase("target", v1alpha1.PhaseRunning)
	if _, err := e.m.StopContainer(ctx, nil, &api.Container{Id: "ctr-target-main"}); err != nil {
		t.Fatal(err)
	}
	adj, _, err := e.m.CreateContainer(ctx, &api.PodSandbox{Namespace: "ml", Name: "target", Uid: "uid-target", RuntimeHandler: e.handler()},
		&api.Container{Id: "ctr-second", Name: "main"})
	if err != nil || adj.GetAnnotations()[AnnotationRestoreFrom] != "" || len(adj.GetCDIDevices()) != 1 {
		t.Fatalf("second container: %v %+v", err, adj)
	}
	e.procs["ctr-second"], e.tool.state[31] = []int{31}, checkpoint.StateRunning
	e.m.ReconcileAll(ctx)
	if w := e.workload("target"); w.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("status %+v", w.Status)
	}
}

// A second export of the same pod never reuses the first, even if the
// registry refuses to delete it.
func TestASecondExportHasItsOwnArtifact(t *testing.T) {
	e, _ := migrationEnv(t)
	first := e.workload("counter").Status.Export.Reference
	e.tool.state[10] = checkpoint.StateCheckpointed
	e.setState("counter", v1alpha1.WorkloadRunning)
	e.waitPhase("counter", v1alpha1.PhaseRunning)
	time.Sleep(2 * time.Millisecond)
	e.setState("counter", v1alpha1.WorkloadExported)
	w := e.waitPhase("counter", v1alpha1.PhaseExported)
	if w.Status.Export == nil || w.Status.Export.Reference == first {
		t.Fatalf("export %+v, the first was %s", w.Status.Export, first)
	}
	if l := e.lease("counter"); l.Annotations[annotationReference] != w.Status.Export.Reference || holder(l) != "" {
		t.Fatalf("lease %+v", l)
	}
}

// The agent restarts after it offered the export and before the status says so.
func TestRestartDuringAnExportChecksTheLease(t *testing.T) {
	e, _ := migrationEnv(t)
	st := e.workload("counter").Status
	st.Phase = v1alpha1.PhaseExporting
	e.setStatus("counter", st)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "counter", UID: "uid-counter"}}
	delete(e.procs, "ctr-counter-main")
	e.restart()
	e.connect(map[*corev1.Pod]*api.ContainerAdjustment{pod: {Annotations: map[string]string{AnnotationVisibleGPUs: "GPU-a", AnnotationGPUCount: "1"}}})
	e.m.ReconcileAll(context.Background())
	if w := e.workload("counter"); w.Status.Phase != v1alpha1.PhaseExported {
		t.Fatalf("status %+v", w.Status)
	}
}
