package workload

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/nri/pkg/api"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
)

// fakeParker simulates the shim: it writes a file into the image directory.
type fakeParker struct {
	mu    sync.Mutex
	calls []string
	fail  bool
}

func (p *fakeParker) Park(_ context.Context, id, dir string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, "park "+id)
	if p.fail {
		return os.ErrPermission
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "pages-1.img"), make([]byte, 1000), 0o600)
}

func (p *fakeParker) Restore(_ context.Context, id string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, "restore "+id)
	return nil
}

// memProcs reports a fixed resident memory per process.
type memProcs struct {
	fakeProcs
	rss int64
}

func (p memProcs) ResidentBytes(int) (int64, int64, error) { return p.rss, 0, nil }

func diskEnv(t *testing.T, gpus ...string) (*env, *fakeParker) {
	e := newEnv(t, gpus...)
	p := &fakeParker{}
	e.m.Parker, e.m.ImageDir = p, t.TempDir()
	return e, p
}

func TestParkAndRestore(t *testing.T) {
	e, p := diskEnv(t, "GPU-a", "GPU-b")
	pod := e.pod("model", 1, "")
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())

	e.setState("model", v1alpha1.WorkloadDisk)
	w := e.workload("model")
	if w.Status.Phase != v1alpha1.PhaseDisk || w.Status.Image != "model" || w.Status.LastParkSeconds == "" || len(w.Status.Containers[0].LeasedGPUs) != 0 {
		t.Fatalf("after park: %+v", w.Status)
	}
	if !slices.Equal(p.calls, []string{"park ctr-model-main"}) {
		t.Fatalf("calls %v", p.calls)
	}
	meta, err := readImageMeta(e.m.imageDir("ml", "model", "main"))
	if err != nil || meta.PodUID != pod.UID || !slices.Equal(meta.Physical, []string{"GPU-a"}) {
		t.Fatalf("image meta %+v %v", meta, err)
	}
	usage, images := e.m.Tiers()
	if len(images) != 1 || images[0].Pod != "model" || usage.DiskUsedBytes == 0 {
		t.Fatalf("tiers %+v %+v", usage, images)
	}

	// Back from disk straight to running: restore, then resume.
	e.setState("model", v1alpha1.WorkloadRunning)
	w = e.workload("model")
	if w.Status.Phase != v1alpha1.PhaseRunning || w.Status.LastRestoreSeconds == "" || !slices.Equal(w.Status.Containers[0].LeasedGPUs, []string{"GPU-a"}) {
		t.Fatalf("after restore: %+v", w.Status)
	}
	if e.tool.state[10] != checkpoint.StateRunning {
		t.Fatalf("process not running: %v", e.tool.state)
	}

	// Deleting the pod's container deletes its image.
	_ = e.m.RemoveContainer(context.Background(), nil, &api.Container{Id: "ctr-model-main"})
	if _, err := os.Stat(e.m.imageDir("ml", "model", "main")); !os.IsNotExist(err) {
		t.Fatalf("image not deleted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(e.m.ImageDir, "ml")); !os.IsNotExist(err) {
		t.Fatalf("empty directories left: %v", err)
	}
}

func TestDiskWithoutShimStaysSuspended(t *testing.T) {
	e := newEnv(t, "GPU-a")
	pod := e.pod("model", 1, "")
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	if w := e.workload("model"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "shim") {
		t.Fatalf("status %+v", w.Status)
	}
}

func TestFailedParkStaysSuspended(t *testing.T) {
	e, p := diskEnv(t, "GPU-a")
	p.fail = true
	pod := e.pod("model", 1, "")
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	if w := e.workload("model"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "writing to disk failed") {
		t.Fatalf("status %+v", w.Status)
	}
	// Not retried until the spec changes.
	e.m.ReconcileAll(context.Background())
	if len(p.calls) != 1 {
		t.Fatalf("park retried: %v", p.calls)
	}
}

// writeImage puts an image of pod "source" on GPU-a into the image directory.
func writeImage(t *testing.T, e *env, keep bool) string {
	t.Helper()
	dir := e.m.imageDir("ml", "source", "main")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeImageMeta(dir, &imageMeta{Namespace: "ml", Pod: "source", PodUID: "uid-source", Container: "main",
		GPUCount: 1, Visible: []string{"GPU-a"}, Physical: []string{"GPU-a"}, Keep: keep}); err != nil {
		t.Fatal(err)
	}
	return dir
}

func (e *env) restoreFrom(name, image string, standby bool, pids ...int) *api.ContainerAdjustment {
	e.t.Helper()
	ann := map[string]string{AnnotationRestoreFrom: image}
	if standby {
		ann[AnnotationStandby] = "true"
	}
	adj := e.create(name, 1, ann)
	id := "ctr-" + name + "-main"
	e.procs[id] = pids
	for _, pid := range pids {
		e.tool.state[pid] = checkpoint.StateCheckpointed // CRIU brought them back suspended
	}
	return adj
}

func TestRestoreFromImageOntoAnotherGPU(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	dir := writeImage(t, e, true)
	// Another workload holds GPU-a, the GPU of the image.
	if _, err := e.start(e.pod("other", 1, ""), "main", 20); err != nil {
		t.Fatal(err)
	}
	adj := e.restoreFrom("replica", "source", false, 30)
	if got := cdiDevices(adj); len(got) != 2 {
		t.Fatalf("a restored container needs every pool GPU's device: %v", got)
	}
	if adj.GetAnnotations()[AnnotationRestoreFrom] != dir {
		t.Fatalf("annotations %v", adj.GetAnnotations())
	}
	e.m.ReconcileAll(context.Background())
	w := e.workload("replica")
	if w.Status.Phase != v1alpha1.PhaseRunning || !slices.Equal(w.Status.Containers[0].LeasedGPUs, []string{"GPU-b"}) || w.Status.Image != "source" {
		t.Fatalf("status %+v", w.Status)
	}
	if !slices.Contains(e.tool.calls, "restore 30 GPU-a=GPU-b") {
		t.Fatalf("restore without the device map: %v", e.tool.calls)
	}
}

func TestStandbyStaysSuspendedUntilResumed(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	writeImage(t, e, true)
	e.restoreFrom("standby", "source", true, 40)
	e.m.ReconcileAll(context.Background())
	w := e.workload("standby")
	if w.Spec.State != v1alpha1.WorkloadSuspended || w.Status.Phase != v1alpha1.PhaseSuspended || len(e.m.Leases.Free()) != 2 {
		t.Fatalf("standby: spec %+v status %+v free %v", w.Spec, w.Status, e.m.Leases.Free())
	}
	e.setState("standby", v1alpha1.WorkloadRunning)
	if w := e.workload("standby"); w.Status.Phase != v1alpha1.PhaseRunning || len(w.Status.Containers[0].LeasedGPUs) != 1 {
		t.Fatalf("after resume: %+v", w.Status)
	}
}

func TestRestoreFromChecksTheImage(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a")
	for _, image := range []string{"missing", "../etc", "source/../x"} {
		pod := e.pod("bad-"+strings.NewReplacer(".", "", "/", "").Replace(image), 1, "")
		pod.Annotations = map[string]string{AnnotationRestoreFrom: image}
		if err := e.c.Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		if _, _, err := e.m.CreateContainer(context.Background(),
			&api.PodSandbox{Namespace: pod.Namespace, Name: pod.Name, Uid: string(pod.UID)},
			&api.Container{Id: "x-" + pod.Name, Name: "main"}); err == nil {
			t.Fatalf("%q: no error", image)
		}
	}
}

func TestKeptImageSurvivesItsPod(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a")
	pod := e.pod("model", 1, "")
	pod.Annotations = map[string]string{AnnotationKeepImage: "true"}
	if err := e.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	_ = e.m.RemoveContainer(context.Background(), nil, &api.Container{Id: "ctr-model-main"})
	if _, err := readImageMeta(e.m.imageDir("ml", "model", "main")); err != nil {
		t.Fatalf("kept image deleted: %v", err)
	}
}

func TestRAMBudgetMovesTheLongestSuspendedToDisk(t *testing.T) {
	e, p := diskEnv(t, "GPU-a", "GPU-b")
	e.m.Procs = memProcs{fakeProcs: e.procs, rss: 30 << 30}
	e.m.RAMBudget = 40 << 30
	e.m.SetGPUMemory(map[string]int64{"GPU-a": 20 << 30, "GPU-b": 20 << 30})
	if _, err := e.start(e.pod("old", 1, ""), "main", 10); err != nil {
		t.Fatal(err)
	}
	if _, err := e.start(e.pod("new", 1, ""), "main", 20); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("old", v1alpha1.WorkloadSuspended)
	e.setState("new", v1alpha1.WorkloadSuspended)
	if w := e.workload("new"); w.Status.Phase != v1alpha1.PhaseSuspended {
		t.Fatalf("new: %+v", w.Status)
	}
	old := e.workload("old")
	if old.Spec.State != v1alpha1.WorkloadDisk || old.Status.Phase != v1alpha1.PhaseDisk || !slices.Equal(p.calls, []string{"park ctr-old-main"}) {
		t.Fatalf("old: spec %+v status %+v calls %v", old.Spec, old.Status, p.calls)
	}
}

func TestRAMBudgetWithoutDiskRefusesTheSuspend(t *testing.T) {
	e := newEnv(t, "GPU-a")
	e.m.Procs = memProcs{fakeProcs: e.procs, rss: 1 << 30}
	e.m.RAMBudget = 10 << 30
	e.m.SetGPUMemory(map[string]int64{"GPU-a": 20 << 30})
	if _, err := e.start(e.pod("model", 1, ""), "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadSuspended)
	if w := e.workload("model"); w.Status.Phase != v1alpha1.PhaseRunning || !strings.Contains(w.Status.Message, "RAM budget") {
		t.Fatalf("status %+v", w.Status)
	}
}

func TestRestoredContainerWaitsForItsProcesses(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	writeImage(t, e, true)
	e.restoreFrom("replica", "source", false) // CRIU has not brought any process back yet
	e.m.ReconcileAll(context.Background())
	if w := e.workload("replica"); w.Status.Phase != v1alpha1.PhaseRestoring || len(e.m.Leases.Free()) != 2 {
		t.Fatalf("status %+v, free %v", w.Status, e.m.Leases.Free())
	}
	e.procs["ctr-replica-main"] = []int{50}
	e.tool.state[50] = checkpoint.StateCheckpointed
	e.m.ReconcileAll(context.Background())
	if w := e.workload("replica"); w.Status.Phase != v1alpha1.PhaseRunning {
		t.Fatalf("once the process is back it resumes: %+v", w.Status)
	}
}

func TestImageOfAJobMountsCudaCheckpoint(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	e.m.LaunchJob = "/usr/local/bin/cuda-checkpoint"
	dir := writeImage(t, e, true)
	meta, _ := readImageMeta(dir)
	meta.LaunchJob = true
	if err := writeImageMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	adj := e.restoreFrom("replica", "source", true, 60)
	if m := adj.GetMounts(); len(m) != 1 || m[0].GetDestination() != LaunchJobPath {
		t.Fatalf("CRIU needs the mount of the original container: %v", m)
	}
}

// A container started with runc would really end on a checkpoint with exit.
func TestDiskNeedsTheShim(t *testing.T) {
	e, p := diskEnv(t, "GPU-a")
	e.runc = true
	pod := e.pod("model", 1, "")
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	if w := e.workload("model"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "shim") || len(p.calls) != 0 {
		t.Fatalf("status %+v calls %v", w.Status, p.calls)
	}
}

func TestImagesReportTheirPageCacheShare(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "ml", "model", "main")
	if err := os.MkdirAll(img, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(img, "pages-1.img"), make([]byte, 1<<20), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeImageMeta(img, &imageMeta{Namespace: "ml", Pod: "model", Container: "main", GPUCount: 1, Keep: true}); err != nil {
		t.Fatal(err)
	}
	if err := warmDir(context.Background(), img); err != nil {
		t.Fatal(err)
	}
	m := &Manager{ImageDir: dir}
	imgs := m.Images()
	if len(imgs) != 1 || imgs[0].SizeBytes < 1<<20 {
		t.Fatalf("images %+v", imgs)
	}
	if runtime.GOOS == "linux" && imgs[0].CachedBytes < 1<<20 {
		t.Fatalf("a file just read is not reported as cached: %+v", imgs[0])
	}
}

// connProcs reports a connection from outside the pod.
type connProcs struct {
	fakeProcs
	conns []string
}

func (c connProcs) ExternalConnections(int) ([]string, error) { return c.conns, nil }

// A kept image is not written while a connection from outside the pod is
// open: no other pod could restore it.
func TestKeptImageWaitsForExternalConnections(t *testing.T) {
	old := connectionWait
	connectionWait = 0
	defer func() { connectionWait = old }()
	e, p := diskEnv(t, "GPU-a")
	pod := e.pod("model", 1, "")
	pod.Annotations = map[string]string{AnnotationKeepImage: "true"}
	if err := e.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.Procs = connProcs{fakeProcs: e.procs, conns: []string{"10.0.0.1:41234"}}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	if w := e.workload("model"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "10.0.0.1:41234") || len(p.calls) != 0 {
		t.Fatalf("status %+v calls %v", w.Status, p.calls)
	}
}
