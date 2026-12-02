package workload

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

var pruneNow = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// pruneEnv is a node with the namespace ml and a clock at pruneNow.
func pruneEnv(t *testing.T) *env {
	t.Helper()
	e, _ := diskEnv(t, "GPU-a")
	e.m.Now = func() time.Time { return pruneNow }
	if err := e.c.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ml"}}); err != nil {
		t.Fatal(err)
	}
	return e
}

// keptImage writes a kept image of the pod name in ml, written age ago and
// owned by the model owner, if not empty.
func keptImage(t *testing.T, e *env, name, owner string, age time.Duration) string {
	t.Helper()
	dir := e.m.imageDir("ml", name, "main")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := &imageMeta{Namespace: "ml", Pod: name, PodUID: types.UID("uid-" + name), Container: "main", GPUCount: 1,
		Keep: true, Created: pruneNow.Add(-age)}
	if owner != "" {
		meta.Owner = &metav1.OwnerReference{APIVersion: v1alpha1.GroupVersion.String(), Kind: "Model", Name: owner, UID: types.UID("uid-model-" + owner)}
	}
	if err := writeImageMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
	return dir
}

// model creates a ready model with the image on this node, gpu-01, and
// another one on gpu-02.
func (e *env) model(name, image string) {
	e.t.Helper()
	// The fake client has no status subresource for models; Create keeps
	// the status.
	m := &v1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: name, UID: types.UID("uid-model-" + name)},
		Status: v1alpha1.ModelStatus{Phase: v1alpha1.ModelReady, Nodes: []v1alpha1.ModelNode{
			{Name: "gpu-01", Phase: v1alpha1.ModelReady, Image: image},
			{Name: "gpu-02", Phase: v1alpha1.ModelReady, Image: image + "-other"},
		}}}
	if err := e.c.Create(context.Background(), m); err != nil {
		e.t.Fatal(err)
	}
}

func exists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, imageMetaFile))
	return err == nil
}

func TestPruneDeletesImagesOfGoneNamespaces(t *testing.T) {
	e := pruneEnv(t)
	live := keptImage(t, e, "live", "", time.Hour)
	other := e.m.imageDir("gone", "old", "main")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeImageMeta(other, &imageMeta{Namespace: "gone", Pod: "old", PodUID: "uid-old", Container: "main", Keep: true}); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(context.Background())
	if !exists(live) {
		t.Fatal("the kept image of a live namespace was deleted")
	}
	if exists(other) {
		t.Fatal("the image of a gone namespace stayed")
	}
	if _, err := os.Stat(filepath.Join(e.m.ImageDir, "gone")); !os.IsNotExist(err) {
		t.Fatalf("the directory of the gone namespace stayed: %v", err)
	}
}

func TestPruneFollowsTheModel(t *testing.T) {
	e := pruneEnv(t)
	e.model("llm", "llm-new")
	current := keptImage(t, e, "llm-new", "llm", time.Hour)
	young := keptImage(t, e, "llm-young", "llm", time.Minute)
	old := keptImage(t, e, "llm-old", "llm", time.Hour)
	orphan := keptImage(t, e, "gone-1", "gone", time.Minute)
	e.m.PruneImages(context.Background())
	if !exists(current) {
		t.Fatal("the model's image was deleted")
	}
	if !exists(young) {
		t.Fatal("a young image was deleted, the model may still take it over")
	}
	if exists(old) {
		t.Fatal("a superseded image stayed")
	}
	if exists(orphan) {
		t.Fatal("the image of a gone model stayed")
	}
}

func TestPruneDeletesImagesOfNodesTheModelLeft(t *testing.T) {
	e := pruneEnv(t)
	m := &v1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "llm", UID: "uid-model-llm"},
		Status: v1alpha1.ModelStatus{Phase: v1alpha1.ModelReady, Nodes: []v1alpha1.ModelNode{{Name: "gpu-02", Phase: v1alpha1.ModelReady, Image: "llm-2"}}}}
	if err := e.c.Create(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	old := keptImage(t, e, "llm-1", "llm", time.Hour)
	young := keptImage(t, e, "llm-3", "llm", time.Minute)
	e.m.PruneImages(context.Background())
	if exists(old) {
		t.Fatal("the image of a node the model left stayed")
	}
	if !exists(young) {
		t.Fatal("a young image was deleted")
	}
}

func TestPruneDeletesImagesOfAnEarlierModelOfTheSameName(t *testing.T) {
	e := pruneEnv(t)
	dir := keptImage(t, e, "llm-1", "llm", time.Minute)
	m := &v1alpha1.Model{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "llm", UID: "uid-other"}}
	if err := e.c.Create(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(context.Background())
	if exists(dir) {
		t.Fatal("the image of the earlier model stayed")
	}
}

func TestPruneKeepsImagesInUse(t *testing.T) {
	e := pruneEnv(t)
	restoring := keptImage(t, e, "gone-a", "gone", time.Hour)
	source := keptImage(t, e, "gone-b", "gone", time.Hour)
	ctx := context.Background()
	for _, p := range []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "replica", Annotations: map[string]string{AnnotationRestoreFrom: "gone-a"}},
			Spec: corev1.PodSpec{NodeName: "gpu-01"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "gone-b", UID: "uid-gone-b"}, Spec: corev1.PodSpec{NodeName: "gpu-01"}},
	} {
		if err := e.c.Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	e.m.PruneImages(ctx)
	if !exists(restoring) || !exists(source) {
		t.Fatal("an image in use was deleted")
	}
	// A pod on another node or one that ended does not hold the image.
	p := &corev1.Pod{}
	if err := e.c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "replica"}, p); err != nil {
		t.Fatal(err)
	}
	p.Status.Phase = corev1.PodSucceeded
	if err := e.c.Status().Update(ctx, p); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(ctx)
	if exists(restoring) {
		t.Fatal("the image stayed after the pod restoring from it ended")
	}
}

func TestPruneLeavesImagesThatAreNotKept(t *testing.T) {
	e := pruneEnv(t)
	dir := e.m.imageDir("gone", "parked", "main")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeImageMeta(dir, &imageMeta{Namespace: "gone", Pod: "parked", Container: "main"}); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(context.Background())
	if !exists(dir) {
		t.Fatal("an image that is not kept was deleted; it goes with its pod")
	}
}

func TestParkRecordsTheOwnerOfThePod(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a")
	pod := e.pod("build", 1, "")
	ctrl := true
	pod.Annotations = map[string]string{AnnotationKeepImage: "true"}
	pod.OwnerReferences = []metav1.OwnerReference{{APIVersion: "kybernate.io/v1alpha1", Kind: "Model", Name: "llm", UID: "uid-llm", Controller: &ctrl}}
	if err := e.c.Update(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if _, err := e.start(pod, "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("build", v1alpha1.WorkloadDisk)
	_, images := e.m.Tiers()
	if len(images) != 1 || images[0].Owner == nil || images[0].Owner.Name != "llm" || images[0].Owner.Kind != "Model" || images[0].CreationTime == nil {
		t.Fatalf("images %+v", images)
	}
	meta, err := readImageMeta(e.m.imageDir("ml", "build", "main"))
	if err != nil || meta.Owner == nil || meta.Owner.UID != "uid-llm" {
		t.Fatalf("meta %+v %v", meta, err)
	}
}

func TestHostMemory(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meminfo")
	if err := os.WriteFile(p, []byte("MemTotal:       65536 kB\nMemFree:  1024 kB\nMemAvailable:   32768 kB\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	total, avail, err := HostMemory(p)
	if err != nil || total != 64<<20 || avail != 32<<20 {
		t.Fatalf("total %d available %d err %v", total, avail, err)
	}
	e, _ := diskEnv(t)
	e.m.MemInfo = p
	usage, _ := e.m.Tiers()
	if usage.RAMTotalBytes != 64<<20 || usage.RAMAvailableBytes != 32<<20 {
		t.Fatalf("usage %+v", usage)
	}
}
