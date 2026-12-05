package workload

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/registry/registrytest"
)

func withProfile(e *env, hash string) {
	e.m.Profile = func() *v1alpha1.NodeProfile { return &v1alpha1.NodeProfile{Hash: hash, Complete: true} }
}

func setImageProfile(t *testing.T, dir, hash string) {
	t.Helper()
	meta, err := readImageMeta(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta.Profile = hash
	if err := writeImageMeta(dir, meta); err != nil {
		t.Fatal(err)
	}
}

func TestParkRecordsTheProfile(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a")
	withProfile(e, "prof1")
	if _, err := e.start(e.pod("model", 1, ""), "main", 10); err != nil {
		t.Fatal(err)
	}
	e.m.ReconcileAll(context.Background())
	e.setState("model", v1alpha1.WorkloadDisk)
	meta, err := readImageMeta(e.m.imageDir("ml", "model", "main"))
	if err != nil || meta.Profile != "prof1" {
		t.Fatalf("meta %+v, %v", meta, err)
	}
}

func TestAnImageOfAnotherProfileIsNotRestored(t *testing.T) {
	for _, written := range []string{"old", ""} {
		e, _ := diskEnv(t, "GPU-a", "GPU-b")
		withProfile(e, "new")
		dir := writeImage(t, e, true)
		setImageProfile(t, dir, written)
		if imgs := e.m.Images(); len(imgs) != 0 {
			t.Fatalf("profile %q: a stale image is listed: %+v", written, imgs)
		}
		pod := e.pod("replica", 1, "")
		pod.Annotations = map[string]string{AnnotationRestoreFrom: "source"}
		if err := e.c.Update(context.Background(), pod); err != nil {
			t.Fatal(err)
		}
		_, _, err := e.m.CreateContainer(context.Background(),
			&api.PodSandbox{Namespace: pod.Namespace, Name: pod.Name, Uid: string(pod.UID), RuntimeHandler: e.handler()},
			&api.Container{Id: "ctr-replica-main", Name: "main"})
		if err == nil || !strings.Contains(err.Error(), "cannot be restored") {
			t.Fatalf("profile %q: restore not refused: %v", written, err)
		}
	}
}

func TestAnImageOfTheSameProfileIsRestored(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	withProfile(e, "prof1")
	setImageProfile(t, writeImage(t, e, true), "prof1")
	if imgs := e.m.Images(); len(imgs) != 1 {
		t.Fatalf("images %+v", imgs)
	}
	e.restoreFrom("replica", "source", false, 30)
}

func TestAnIncompleteProfileKeepsImages(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	e.m.Profile = func() *v1alpha1.NodeProfile { return &v1alpha1.NodeProfile{Hash: "x", Missing: []string{"criu"}} }
	setImageProfile(t, writeImage(t, e, true), "old")
	if imgs := e.m.Images(); len(imgs) != 1 {
		t.Fatalf("images %+v", imgs)
	}
	e.restoreFrom("replica", "source", false, 30)
}

func TestPruneDeletesStaleImages(t *testing.T) {
	e := pruneEnv(t)
	withProfile(e, "new")
	stale := keptImage(t, e, "stale", "llm", time.Hour)
	setImageProfile(t, stale, "old")
	legacy := keptImage(t, e, "legacy", "", time.Hour)
	current := keptImage(t, e, "current", "", time.Hour)
	setImageProfile(t, current, "new")
	// The pod that wrote this image still runs; its processes may read it
	// back, they never left the node.
	parked := keptImage(t, e, "parked", "", time.Hour)
	setImageProfile(t, parked, "old")
	if err := e.c.Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "parked", UID: "uid-parked"}}); err != nil {
		t.Fatal(err)
	}
	// A pod restoring from the stale image does not keep it.
	if err := e.c.Create(context.Background(), &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "standby",
		Annotations: map[string]string{AnnotationRestoreFrom: "stale"}}, Spec: corev1.PodSpec{NodeName: e.m.NodeName}}); err != nil {
		t.Fatal(err)
	}
	e.m.PruneImages(context.Background())
	if exists(stale) || exists(legacy) {
		t.Fatal("stale images were kept")
	}
	if !exists(current) || !exists(parked) {
		t.Fatal("an image that can still be restored was deleted")
	}
}

func TestAStaleImageIsNotPushed(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	e := registryEnv(t, reg, "prof1")
	dir := modelImage(t, e, "llm-build-a")
	setImageProfile(t, dir, "prof0")
	e.m.pushModelImages(context.Background())
	if reg.Pushed != 0 {
		t.Fatalf("a stale image went to the registry: %d blobs", reg.Pushed)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
