package workload

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

func (e *env) namespace(uid string) {
	e.t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ml"}}
	_ = e.c.Delete(context.Background(), ns)
	ns = &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ml", UID: types.UID(uid)}}
	if err := e.c.Create(context.Background(), ns); err != nil {
		e.t.Fatal(err)
	}
}

func TestAnImageStaysInItsNamespace(t *testing.T) {
	ctx := context.Background()
	e, _ := diskEnv(t, "GPU-a")
	e.namespace("ns-1")
	pod := e.pod("source", 1, "")
	pod.Annotations = map[string]string{AnnotationKeepImage: "true"}
	if err := e.c.Update(ctx, pod); err != nil {
		t.Fatal(err)
	}
	e.mustStart(pod, 10)
	e.setState("source", v1alpha1.WorkloadDisk)
	e.deletePod("source")
	restore := func(name string) error {
		p := e.pod(name, 1, "")
		p.Annotations = map[string]string{AnnotationRestoreFrom: "source"}
		if err := e.c.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
		_, err := e.start(p, "main", 20)
		return err
	}
	if err := restore("same"); err != nil {
		t.Fatal(err)
	}
	e.deletePod("same")
	e.namespace("ns-2")
	if err := restore("other"); err == nil || !strings.Contains(err.Error(), "earlier namespace") {
		t.Fatalf("a new namespace of the same name restored the image: %v", err)
	}
	e.deletePod("other")
	e.m.PruneImages(ctx)
	if exists(e.m.imageDir("ml", "source", "main")) {
		t.Fatal("the image of the earlier namespace stays")
	}
}

func TestTheDiskBudgetOfANamespace(t *testing.T) {
	e, _ := diskEnv(t, "GPU-a", "GPU-b")
	e.m.Procs = memProcs{e.procs, 1000}
	e.m.NamespaceDiskBudget = 2500
	e.mustStart(e.pod("a", 1, ""), 10)
	e.mustStart(e.pod("b", 1, ""), 20)
	e.setState("a", v1alpha1.WorkloadDisk)
	if w := e.workload("a"); w.Status.Phase != v1alpha1.PhaseDisk {
		t.Fatalf("within the budget %+v", w.Status)
	}
	e.m.NamespaceDiskBudget = 1500
	e.setState("b", v1alpha1.WorkloadDisk)
	if w := e.workload("b"); w.Status.Phase != v1alpha1.PhaseSuspended || !strings.Contains(w.Status.Message, "for the namespace ml") {
		t.Fatalf("beyond the budget %+v", w.Status)
	}
}
