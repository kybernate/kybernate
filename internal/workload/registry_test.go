package workload

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/registry"
	"github.com/kybernate/kybernate/internal/registry/registrytest"
)

func registryEnv(t *testing.T, reg *registrytest.Registry, profile string) *env {
	t.Helper()
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	c, err := registry.New(registry.Config{Repository: reg.Host() + "/kyb", PlainHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	e.m.Registry = c
	e.m.Profile = func() *v1alpha1.NodeProfile { return &v1alpha1.NodeProfile{Hash: profile, Complete: true} }
	e.m.init()
	e.m.transfers.failed = map[string]bool{}
	return e
}

// modelImage writes the kept image of a build pod of the model llm.
func modelImage(t *testing.T, e *env, pod string) string {
	t.Helper()
	dir := e.m.imageDir("ml", pod, "main")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("x", 2000)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeImageMeta(dir, &imageMeta{Namespace: "ml", Pod: pod, PodUID: types.UID("uid-" + pod), Container: "main",
		GPUCount: 1, Visible: []string{"GPU-a"}, Physical: []string{"GPU-a"}, Keep: true, Created: time.Now(), TemplateHash: "1a2b3c4d5e", Profile: e.m.Profile().Hash,
		Owner: &metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Model", Name: "llm", UID: "uid-model-llm"}}); err != nil {
		t.Fatal(err)
	}
	// A work directory of CRIU next to the image does not go to the registry.
	if err := os.MkdirAll(dir+".work", 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir+".work", "dump.log"), []byte("log"), 0o600)
	return dir
}

func lastTransfer(e *env) v1alpha1.ImageTransfer {
	ts := e.m.Transfers()
	if len(ts) == 0 {
		return v1alpha1.ImageTransfer{}
	}
	return ts[0]
}

func TestPushAndFetchModelImage(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	a := registryEnv(t, reg, "prof1")
	modelImage(t, a, "llm-build-a")
	a.m.pushModelImages(ctx)
	ref := reg.Host() + "/kyb/models/ml/llm:1a2b3c4d5e-prof1"
	if tr := lastTransfer(a); tr.Direction != v1alpha1.TransferPush || tr.Phase != v1alpha1.TransferSucceeded || tr.Reference != ref || tr.Bytes == 0 {
		t.Fatalf("push %+v", tr)
	}
	_, images := a.m.Tiers()
	if len(images) != 1 || images[0].Registry == nil || images[0].Registry.Reference != ref || images[0].Registry.Fetched {
		t.Fatalf("images %+v", images)
	}
	// Pushed once.
	pushed := reg.Pushed
	a.m.pushModelImages(ctx)
	if reg.Pushed != pushed {
		t.Fatal("pushed again")
	}

	// A node with the same profile fetches it under its own name.
	b := registryEnv(t, reg, "prof1")
	f := v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-b", Reference: ref, Model: "llm", ModelUID: "uid-model-llm"}
	b.m.fetchModelImage(ctx, f)
	if tr := lastTransfer(b); tr.Direction != v1alpha1.TransferFetch || tr.Phase != v1alpha1.TransferSucceeded {
		t.Fatalf("fetch %+v", tr)
	}
	meta, err := readImageMeta(b.m.imageDir("ml", "llm-build-b", "main"))
	if err != nil || meta.Pod != "llm-build-b" || meta.PodUID != "" || !meta.Keep || meta.Owner == nil || meta.Owner.UID != "uid-model-llm" ||
		meta.Registry == nil || !meta.Registry.Fetched || meta.TemplateHash != "1a2b3c4d5e" {
		t.Fatalf("fetched meta %+v %v", meta, err)
	}
	if _, err := os.Stat(b.m.imageDir("ml", "llm-build-b", "main") + ".work"); !os.IsNotExist(err) {
		t.Fatal("the work directory of CRIU was pushed")
	}
	if b2, _ := os.ReadFile(filepath.Join(b.m.imageDir("ml", "llm-build-b", "main"), "pages-1.img")); len(b2) != 2000 {
		t.Fatal("the pages were not fetched")
	}
	// A fetched image is not pushed again.
	b.m.pushModelImages(ctx)
	if reg.Pushed != pushed {
		t.Fatal("a fetched image was pushed")
	}
}

func TestFetchRefusesAnotherProfileAndCorruptImages(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	a := registryEnv(t, reg, "prof1")
	modelImage(t, a, "llm-build-a")
	a.m.pushModelImages(ctx)
	ref := reg.Host() + "/kyb/models/ml/llm:1a2b3c4d5e-prof1"

	other := registryEnv(t, reg, "prof2")
	other.m.fetchModelImage(ctx, v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-o", Reference: ref, Model: "llm"})
	if tr := lastTransfer(other); tr.Phase != v1alpha1.TransferFailed || !strings.Contains(tr.Message, "profile") {
		t.Fatalf("fetch on another profile %+v", tr)
	}
	if _, images := other.m.Tiers(); len(images) != 0 {
		t.Fatalf("images %+v", images)
	}

	reg.Corrupt(2000)
	b := registryEnv(t, reg, "prof1")
	f := v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-b", Reference: ref, Model: "llm"}
	b.m.fetchModelImage(ctx, f)
	if tr := lastTransfer(b); tr.Phase != v1alpha1.TransferFailed || !strings.Contains(tr.Message, "corrupt") {
		t.Fatalf("fetch of a corrupt image %+v", tr)
	}
	if _, images := b.m.Tiers(); len(images) != 0 {
		t.Fatalf("a corrupt image appeared: %+v", images)
	}
	if entries, _ := os.ReadDir(filepath.Join(b.m.ImageDir, fetchDir, "ml")); len(entries) != 0 {
		t.Fatalf("parts of the fetch are left: %v", entries)
	}
	// Not tried again until the gateway asks anew.
	n := len(b.m.Transfers())
	b.m.SetFetchImages([]v1alpha1.ImageFetch{f})
	b.m.fetchModelImage(ctx, f)
	if len(b.m.Transfers()) != n || lastTransfer(b).Phase != v1alpha1.TransferFailed {
		t.Fatal("a failed fetch was tried again")
	}
}

// waitPhase reconciles until the workload reaches the phase.
func (e *env) waitPhase(name string, phase v1alpha1.WorkloadPhase) *v1alpha1.GPUWorkload {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		e.m.ReconcileAll(context.Background())
		w := e.workload(name)
		if w.Status.Phase == phase {
			return w
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("%s stays %s (%s), not %s", name, w.Status.Phase, w.Status.Message, phase)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *env) lease(source string) *coordinationv1.Lease {
	e.t.Helper()
	l := &coordinationv1.Lease{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: MigrationLeaseName(source)}, l); err != nil {
		return nil
	}
	return l
}

// migrate creates the container of a pod that continues source and returns
// the error of CreateContainer.
func (e *env) migrate(name, source string, pids ...int) (*api.ContainerAdjustment, error) {
	e.t.Helper()
	pod := &corev1.Pod{}
	if err := e.c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: name}, pod); err != nil {
		pod = e.pod(name, 1, "")
		pod.Annotations = map[string]string{AnnotationMigrateFrom: source}
		if err := e.c.Update(context.Background(), pod); err != nil {
			e.t.Fatal(err)
		}
	}
	id := "ctr-" + name + "-main"
	adj, _, err := e.m.CreateContainer(context.Background(),
		&api.PodSandbox{Namespace: "ml", Name: name, Uid: string(pod.UID), RuntimeHandler: e.handler()},
		&api.Container{Id: id, Name: "main"})
	if err == nil {
		e.procs[id] = pids
		for _, pid := range pids {
			e.tool.state[pid] = checkpoint.StateCheckpointed
		}
	}
	return adj, err
}

func (e *env) exportCounter() {
	e.t.Helper()
	if _, err := e.start(e.pod("counter", 1, ""), "main", 10); err != nil {
		e.t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("counter", v1alpha1.WorkloadExported)
	w := e.waitPhase("counter", v1alpha1.PhaseExported)
	if w.Status.Export == nil || w.Status.Export.Profile != "prof1" || w.Status.Export.Digest == "" || w.Status.Export.TakenBy != "" {
		e.t.Fatalf("export %+v", w.Status.Export)
	}
}

func TestExportAndMigrate(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	l := e.lease("counter")
	if l == nil || holder(l) != "" || l.Annotations[annotationSourceUID] != "uid-counter" {
		t.Fatalf("lease %+v", l)
	}
	if tags := reg.Tags("kyb/workloads/ml/counter"); len(tags) != 1 {
		t.Fatalf("tags %v", tags)
	}

	// The new pod takes the Lease and waits for the fetch.
	if _, err := e.migrate("counter-new", "counter"); err == nil || !strings.Contains(err.Error(), "fetching") {
		t.Fatalf("first create: %v", err)
	}
	if l := e.lease("counter"); holder(l) != "uid-counter-new" || l.Annotations[annotationTakenBy] != "ml/counter-new" || len(l.OwnerReferences) != 0 {
		t.Fatalf("lease after the take %+v", l)
	}
	var adj *api.ContainerAdjustment
	var err error
	for i := 0; i < 250; i++ {
		if adj, err = e.migrate("counter-new", "counter", 30); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	image := filepath.Base(filepath.Dir(adj.GetAnnotations()[AnnotationRestoreFrom]))
	if !strings.HasPrefix(image, "counter-uidcounter-") {
		t.Fatalf("restores from %v", adj.GetAnnotations())
	}
	w := e.waitPhase("counter-new", v1alpha1.PhaseRunning)
	if w.Status.MigratedFrom != "ml/counter" || w.Status.Image != image {
		t.Fatalf("status %+v", w.Status)
	}
	// The artifact goes once the workload runs.
	deadline := time.Now().Add(2 * time.Second)
	for len(reg.Tags("kyb/workloads/ml/counter")) != 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if tags := reg.Tags("kyb/workloads/ml/counter"); len(tags) != 0 {
		t.Fatalf("artifact left: %v", tags)
	}

	// Fencing: the source cannot run again, a second pod cannot take it.
	e.setState("counter", v1alpha1.WorkloadRunning)
	w = e.workload("counter")
	if w.Status.Phase != v1alpha1.PhaseExported || !strings.Contains(w.Status.Message, "counter-new") || w.Status.Export.TakenBy != "ml/counter-new" {
		t.Fatalf("source after the take %+v", w.Status)
	}
	if _, err := e.migrate("counter-third", "counter"); err == nil || !strings.Contains(err.Error(), "continued by pod ml/counter-new") {
		t.Fatalf("second take: %v", err)
	}

	// The fetched image goes with the pod that continues the workload.
	e.m.Now = func() time.Time { return time.Now().Add(time.Hour) }
	if err := e.c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ml"}}); err != nil {
		t.Fatal(err)
	}
	dir := e.m.imageDir("ml", image, "main")
	e.m.PruneImages(context.Background())
	if !exists(dir) {
		t.Fatal("the image went while its pod exists")
	}
	if err := e.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "counter-new"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Delete(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "counter"}}); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(context.Background())
	if exists(dir) {
		t.Fatal("the image stayed after its pod was deleted")
	}
}

func TestExportCanBeCancelled(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	e.setState("counter", v1alpha1.WorkloadRunning)
	w := e.waitPhase("counter", v1alpha1.PhaseRunning)
	if w.Status.Export != nil {
		t.Fatalf("export left %+v", w.Status.Export)
	}
	// The Lease now goes with the source pod.
	if l := e.lease("counter"); holder(l) != "uid-counter" || len(l.OwnerReferences) != 1 || l.OwnerReferences[0].UID != "uid-counter" {
		t.Fatalf("lease %+v", l)
	}
	// A pod that wanted to take it over comes too late.
	if _, err := e.migrate("late", "counter"); err == nil || !strings.Contains(err.Error(), "continued by pod ml/counter already") {
		t.Fatalf("late take: %v", err)
	}
}

func TestMigrationNeedsTheSameProfile(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	e.m.Profile = func() *v1alpha1.NodeProfile { return &v1alpha1.NodeProfile{Hash: "prof2", Complete: true} }
	if _, err := e.migrate("elsewhere", "counter"); err == nil || !strings.Contains(err.Error(), "profile") {
		t.Fatalf("take on another profile: %v", err)
	}
	if holder(e.lease("counter")) != "" {
		t.Fatal("the Lease was taken on another profile")
	}
}

func TestMigrateFromSelf(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	// Without an export, the pod starts fresh with its own GPUs.
	pod := e.pod("db-0", 1, "")
	pod.Annotations = map[string]string{AnnotationMigrateFrom: MigrateFromSelf}
	if err := e.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	adj, err := e.start(pod, "main", 10)
	if err != nil || adj.GetAnnotations()[AnnotationRestoreFrom] != "" {
		t.Fatalf("fresh start: %v %v", err, adj.GetAnnotations())
	}
	e.m.ReconcileAll(context.Background())
	// Export, then the StatefulSet creates the pod anew with another UID.
	e.setState("db-0", v1alpha1.WorkloadExported)
	e.waitPhase("db-0", v1alpha1.PhaseExported)
	_ = e.m.RemoveContainer(context.Background(), nil, &api.Container{Id: "ctr-db-0-main"})
	if err := e.c.Delete(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if err := e.c.Delete(context.Background(), &v1alpha1.GPUWorkload{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "db-0"}}); err != nil {
		t.Fatal(err)
	}
	fresh := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "db-0", UID: "uid-db-0-new",
		Annotations: map[string]string{AnnotationMigrateFrom: MigrateFromSelf}}, Spec: pod.Spec}
	fresh.ResourceVersion = ""
	if err := e.c.Create(context.Background(), fresh); err != nil {
		t.Fatal(err)
	}
	var cerr error
	for i := 0; i < 250; i++ {
		_, _, cerr = e.m.CreateContainer(context.Background(),
			&api.PodSandbox{Namespace: "ml", Name: "db-0", Uid: "uid-db-0-new", RuntimeHandler: e.handler()},
			&api.Container{Id: "ctr-db-0-new", Name: "main"})
		if cerr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cerr != nil {
		t.Fatal(cerr)
	}
	e.procs["ctr-db-0-new"] = []int{40}
	e.tool.state[40] = checkpoint.StateCheckpointed
	w := e.waitPhase("db-0", v1alpha1.PhaseRunning)
	if w.Status.MigratedFrom != "ml/db-0" {
		t.Fatalf("status %+v", w.Status)
	}
}

func TestPushReplacesAnImageWhoseFetchFailed(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	a := registryEnv(t, reg, "prof1")
	modelImage(t, a, "llm-build-a")
	a.m.pushModelImages(ctx)
	ref := reg.Host() + "/kyb/models/ml/llm:1a2b3c4d5e-prof1"
	reg.Corrupt(2000)
	// The node replaced: its fetch fails, it builds, and its push replaces
	// the corrupt image.
	b := registryEnv(t, reg, "prof1")
	b.m.fetchModelImage(ctx, v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-b", Reference: ref, Model: "llm"})
	if lastTransfer(b).Phase != v1alpha1.TransferFailed {
		t.Fatal("the corrupt image was fetched")
	}
	dir := modelImage(t, b, "llm-build-b2")
	_ = os.WriteFile(filepath.Join(dir, "pages-1.img"), []byte(strings.Repeat("y", 2000)), 0o600)
	b.m.pushModelImages(ctx)
	if tr := lastTransfer(b); tr.Direction != v1alpha1.TransferPush || tr.Phase != v1alpha1.TransferSucceeded {
		t.Fatalf("no new push: %+v", tr)
	}
	c := registryEnv(t, reg, "prof1")
	c.m.fetchModelImage(ctx, v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-c", Reference: ref, Model: "llm"})
	if tr := lastTransfer(c); tr.Phase != v1alpha1.TransferSucceeded {
		t.Fatalf("the replaced image does not fetch: %+v", tr)
	}
}

// The users of a namespace can change the migration Lease. A pod still
// continues only the export of its own namespace: a reference to anything
// else is refused, and so is a source UID that would leave the image
// directory.
func TestMigrationRefusesAForeignReferenceInTheLease(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	l := e.lease("counter")
	own := l.Annotations[annotationReference]
	for _, ref := range []string{
		reg.Host() + "/kyb/workloads/other/secret:abc",
		reg.Host() + "/kyb/workloads/ml/other:uidother-1",
		own + "/../../x",
		own + "-latest",
		"",
	} {
		l := e.lease("counter")
		l.Annotations[annotationReference] = ref
		if err := e.c.Update(context.Background(), l); err != nil {
			t.Fatal(err)
		}
		if _, err := e.migrate("counter-new", "counter"); err == nil || !strings.Contains(err.Error(), "which is no export of pod") {
			t.Fatalf("reference %q: %v", ref, err)
		}
	}
	if tr := lastTransfer(e); tr.Direction == v1alpha1.TransferFetch {
		t.Fatalf("fetched %+v", tr)
	}
}

func TestMigrationRefusesAPathInTheSourceUID(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	e.exportCounter()
	l := e.lease("counter")
	l.Annotations[annotationSourceUID] = "/../../../ab"
	if err := e.c.Update(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	if _, err := e.migrate("counter-new", "counter"); err == nil || !strings.Contains(err.Error(), "invalid source UID") {
		t.Fatalf("create: %v", err)
	}
}

// A GPUNode names only images of the model's own repository to fetch.
func TestFetchRefusesAReferenceOutsideTheModelRepository(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	b := registryEnv(t, reg, "prof1")
	ref := reg.Host() + "/kyb/models/other/secret:1a2b3c4d5e-prof1"
	b.m.fetchModelImage(context.Background(), v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-b", Reference: ref, Model: "llm"})
	if tr := lastTransfer(b); tr.Reference == ref {
		t.Fatalf("fetched %+v", tr)
	}
}

func TestFetchStaysWithinTheDiskBudget(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	a := registryEnv(t, reg, "prof1")
	modelImage(t, a, "llm-build-a")
	a.m.pushModelImages(ctx)
	ref := reg.Host() + "/kyb/models/ml/llm:1a2b3c4d5e-prof1"

	b := registryEnv(t, reg, "prof1")
	b.m.DiskBudget = 1 // smaller than any image, but not exhausted yet
	b.m.fetchModelImage(ctx, v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-b", Reference: ref, Model: "llm"})
	if tr := lastTransfer(b); tr.Phase != v1alpha1.TransferFailed || !strings.Contains(tr.Message, "disk budget") {
		t.Fatalf("fetch beyond the budget %+v", tr)
	}
	if _, images := b.m.Tiers(); len(images) != 0 {
		t.Fatalf("an image beyond the budget appeared: %+v", images)
	}
	if b.m.transfers.reserved != 0 {
		t.Fatalf("%d bytes stay reserved", b.m.transfers.reserved)
	}

	c := registryEnv(t, reg, "prof1")
	c.m.DiskBudget = 1 << 30
	c.m.fetchModelImage(ctx, v1alpha1.ImageFetch{Namespace: "ml", Pod: "llm-build-c", Reference: ref, Model: "llm"})
	if tr := lastTransfer(c); tr.Phase != v1alpha1.TransferSucceeded {
		t.Fatalf("fetch within the budget %+v", tr)
	}
	if c.m.transfers.reserved != 0 {
		t.Fatalf("%d bytes stay reserved", c.m.transfers.reserved)
	}
}
