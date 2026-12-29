package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

func testController(ctx context.Context, c client.Client) *Controller {
	r := router.New()
	act := &Activator{Client: c, Router: r, Log: quiet()}
	ctl := &Controller{Client: c, Router: r, Activator: act, Log: quiet(), ctx: ctx,
		builds: map[buildKey]string{}, failed: map[buildKey]*buildFailure{}, wrote: map[types.NamespacedName]time.Time{}, events: make(chan event.GenericEvent, 256)}
	act.OnDone = ctl.Poke
	return ctl
}

// A removed API key stops working although the model cannot be reconciled.
func TestRevokedKeysOfAnInvalidModel(t *testing.T) {
	m := testModel("a", 1)
	m.Spec.Template.Spec.RuntimeClassName = nil
	ctl := testController(context.Background(), newClient(t, m))
	ctl.Router.RequireKeys = true
	ctl.Router.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, KeyHashes: []string{"2c70e12b7a0646f92279f427c7b38e7334d8e5389cff167a1dc30e73f826b683"}}, nil)
	if !ctl.Router.Authorize(keyA, "key") {
		t.Fatal("the key does not work to begin with")
	}
	if _, err := ctl.Reconcile(context.Background(), reconcile.Request{NamespacedName: keyA}); err != nil {
		t.Fatal(err)
	}
	if ctl.Router.Authorize(keyA, "key") {
		t.Fatal("the removed key still works")
	}
}

// Pods that only carry the labels of a build, or refer to a Model that does
// not exist, do not hold builds up.
func TestOnlyBuildsOfModelsCount(t *testing.T) {
	m, b := testModel("a", 1), testModel("b", 1)
	label := podOf(m, "label", v1alpha1.RoleBuild, false)
	label.OwnerReferences = nil
	forged := podOf(testModel("none", 1), "forged", v1alpha1.RoleBuild, false)
	stale := podOf(m, "stale", v1alpha1.RoleBuild, false)
	stale.OwnerReferences[0].UID = "other"
	a := &Activator{Client: newClient(t, m, b, label, forged, stale,
		podOf(b, "b1", v1alpha1.RoleBuild, false), podOf(b, "b2", v1alpha1.RoleBuild, false)), Router: router.New(), Log: quiet(), MaxBuilds: 1}
	if n, err := a.runningBuilds(context.Background()); err != nil || n != 1 {
		t.Fatalf("%d builds, %v; want the one of b", n, err)
	}
	// The limit still holds.
	m2 := testModel("a", 1)
	m2.Name, m2.Status = "c", v1alpha1.ModelStatus{}
	if err := a.Client.Create(context.Background(), m2); err != nil {
		t.Fatal(err)
	}
	if err := a.freeForBuild(context.Background(), "n1", client.ObjectKeyFromObject(m2)); !errors.Is(err, errNothingToDo) {
		t.Fatalf("a build beyond the limit: %v", err)
	}
}

// The controller asks for a standby while another one is being restored.
// It must not do so in a loop.
func TestNoHotLoopWhileAStandbyRestores(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := testModel("a", 1)
	m.Spec.MinStandby = 2
	n := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{
		GPUs:   []v1alpha1.GPU{{UUID: "GPU-0", State: v1alpha1.GPUStateReserved}},
		Images: []v1alpha1.DiskImage{{Namespace: "ml", Pod: imageOf(m), SizeBytes: 1, Kept: true}},
	}}
	ctl := testController(ctx, newClient(t, m, n, podOf(m, "a-s1", v1alpha1.RoleStandby, false), workloadOf("a-s1", v1alpha1.PhaseRestoring)))
	ctl.Poke(keyA)
	count := 0
	end := time.After(recheckDelay * 5 / 2)
	for {
		select {
		case <-end:
			if count < 2 || count > 4 {
				t.Fatalf("%d reconciles in %v", count, recheckDelay*5/2)
			}
			return
		case <-ctl.events:
			if _, err := ctl.Reconcile(ctx, reconcile.Request{NamespacedName: keyA}); err != nil {
				t.Error(err)
			}
			count++
		}
	}
}

func TestWhatHoldsStandbysBack(t *testing.T) {
	m := testModel("a", 1)
	foreign := func() *corev1.Pod {
		p := podOf(m, "s", v1alpha1.RoleStandby, false)
		p.OwnerReferences = nil
		return p
	}
	for _, c := range []struct {
		name string
		objs []client.Object
		busy bool
	}{
		{"suspended", []client.Object{podOf(m, "s", v1alpha1.RoleStandby, false), workloadOf("s", v1alpha1.PhaseSuspended)}, false},
		{"moved to disk", []client.Object{podOf(m, "s", v1alpha1.RoleStandby, false), workloadOf("s", v1alpha1.PhaseDisk)}, false},
		{"restoring", []client.Object{podOf(m, "s", v1alpha1.RoleStandby, false), workloadOf("s", v1alpha1.PhaseRestoring)}, true},
		{"just created", []client.Object{podOf(m, "s", v1alpha1.RoleStandby, false)}, true},
		{"only the label", []client.Object{foreign()}, false},
	} {
		a := &Activator{Client: newClient(t, append(c.objs, m)...), Router: router.New(), Log: quiet()}
		if busy, err := a.restoring(context.Background(), "n1"); err != nil || busy != c.busy {
			t.Errorf("%s: busy %v, %v", c.name, busy, err)
		}
	}
}
