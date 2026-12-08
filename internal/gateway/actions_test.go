package gateway

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

// actionEnv is a controller with model a on n1 and an empty n2.
func actionEnv(t *testing.T, a *v1alpha1.Model, objs ...client.Object) (*Controller, client.Client, context.Context) {
	t.Helper()
	// Generous: under -race on a loaded machine, placing a replica can take
	// seconds. Tests wait for outcomes, not for the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	objs = append(objs, a, gpuNode("n1", 2, 0), gpuNode("n2", 2, 0), readyNode("n2"))
	c := newClient(t, objs...)
	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, HasImage: true}, nil)
	act := &Activator{Client: c, Router: r, Log: quiet(), Poll: 5 * time.Millisecond, DrainTimeout: time.Second}
	ctl := &Controller{Client: c, Router: r, Activator: act, Log: quiet(), ctx: ctx,
		builds: map[buildKey]string{}, failed: map[buildKey]*buildFailure{}, events: make(chan event.GenericEvent, 8)}
	return ctl, c, ctx
}

func pods(t *testing.T, c client.Client) []corev1.Pod {
	t.Helper()
	l := &corev1.PodList{}
	if err := c.List(context.Background(), l); err != nil {
		t.Fatal(err)
	}
	return l.Items
}

// handle runs one action of model a and returns the recorded result.
func handle(t *testing.T, ctl *Controller, c client.Client, ann, value string) *v1alpha1.ModelAction {
	t.Helper()
	ctx := context.Background()
	m := &v1alpha1.Model{}
	if err := c.Get(ctx, keyA, m); err != nil {
		t.Fatal(err)
	}
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations[ann] = value
	if err := c.Update(ctx, m); err != nil {
		t.Fatal(err)
	}
	nodes, err := placement(ctx, c, m)
	if err != nil {
		t.Fatal(err)
	}
	if !ctl.handleAction(ctx, m, pods(t, c), nodes) {
		t.Fatal("no action handled")
	}
	got := &v1alpha1.Model{}
	_ = c.Get(ctx, keyA, got)
	if _, ok := got.Annotations[ann]; ok {
		t.Fatalf("annotation %s not removed", ann)
	}
	if got.Status.LastAction == nil || got.Status.LastAction.Value != value {
		t.Fatalf("last action %+v", got.Status.LastAction)
	}
	return got.Status.LastAction
}

func TestActionWakeStartsAReplica(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.NodeName = ""
	ctl, c, ctx := actionEnv(t, a)
	act := handle(t, ctl, c, AnnotationWake, "2026-12-03T10:00:00Z")
	if !act.Succeeded || act.Kind != v1alpha1.ActionWake {
		t.Fatalf("wake: %+v", act)
	}
	// The start may already have run when the test looks, so a replica pod
	// on n1 counts as much as a queued start.
	for ctl.Activator.queued("n1") == 0 && !replicaOn(t, c, "n1") {
		if ctx.Err() != nil {
			t.Fatal("no start on n1, the node with the image")
		}
		time.Sleep(time.Millisecond)
	}
}

func replicaOn(t *testing.T, c client.Client, node string) bool {
	t.Helper()
	for _, p := range pods(t, c) {
		if p.Spec.NodeName == node && p.Labels[LabelRole] == string(v1alpha1.RoleReplica) {
			return true
		}
	}
	return false
}

func TestActionWakeWithoutImage(t *testing.T) {
	a := testModel("a", 1)
	a.Status.Nodes = nil
	ctl, c, _ := actionEnv(t, a)
	if act := handle(t, ctl, c, AnnotationWake, "now"); act.Succeeded {
		t.Fatalf("wake without an image: %+v", act)
	}
}

func TestActionEndReplicaKeepsMinReplicas(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.MinReplicas = 1
	ctl, c, _ := actionEnv(t, a, podOf(a, "a-1", v1alpha1.RoleReplica, true))
	ctl.Router.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, HasImage: true},
		[]router.Endpoint{{Pod: "a-1", Node: "n1", Addr: "x:1", Ready: true}})
	if act := handle(t, ctl, c, AnnotationEndReplica, "a-1"); act.Succeeded {
		t.Fatalf("ended the last replica below minReplicas: %+v", act)
	}
	if act := handle(t, ctl, c, AnnotationEndReplica, "nope"); act.Succeeded {
		t.Fatalf("ended an unknown pod: %+v", act)
	}

	m := &v1alpha1.Model{}
	_ = c.Get(context.Background(), keyA, m)
	m.Spec.MinReplicas = 0
	_ = c.Update(context.Background(), m)
	if act := handle(t, ctl, c, AnnotationEndReplica, "a-1"); !act.Succeeded {
		t.Fatalf("end replica: %+v", act)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := c.Get(context.Background(), types.NamespacedName{Namespace: "ml", Name: "a-1"}, &corev1.Pod{}); apierrors.IsNotFound(err) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the replica was not ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestActionEndIdle(t *testing.T) {
	a := testModel("a", 1)
	ctl, c, _ := actionEnv(t, a, podOf(a, "a-1", v1alpha1.RoleReplica, true), podOf(a, "a-2", v1alpha1.RoleReplica, true))
	ctl.Router.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, HasImage: true},
		[]router.Endpoint{{Pod: "a-1", Node: "n1", Addr: "x:1", Ready: true}, {Pod: "a-2", Node: "n1", Addr: "x:2", Ready: true}})
	busy, err := ctl.Router.Acquire(context.Background(), keyA)
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Done()
	act := handle(t, ctl, c, AnnotationEndIdle, "now")
	if !act.Succeeded {
		t.Fatalf("end idle: %+v", act)
	}
	left := 0
	for _, p := range pods(t, c) {
		if roleOf(&p) == v1alpha1.RoleReplica {
			left++
			if p.Name != busy.Pod {
				t.Fatalf("the idle replica %s stayed, the busy one is %s", p.Name, busy.Pod)
			}
		}
	}
	if left != 1 {
		t.Fatalf("%d replicas left", left)
	}
}

func TestActionBuild(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.NodeName = ""
	ctl, c, _ := actionEnv(t, a)
	if act := handle(t, ctl, c, AnnotationBuildOn, "elsewhere"); act.Succeeded {
		t.Fatalf("build outside the placement: %+v", act)
	}
	if act := handle(t, ctl, c, AnnotationBuildOn, "n1"); !act.Succeeded || ctl.Activator.BuildWanted(keyA, "n1") {
		t.Fatalf("build on a node with an image: %+v", act)
	}
	if act := handle(t, ctl, c, AnnotationBuildOn, "n2"); !act.Succeeded || !ctl.Activator.BuildWanted(keyA, "n2") {
		t.Fatalf("build on n2: %+v", act)
	}
}

func TestKeepMinReplicas(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.MinReplicas = 1
	ctl, _, _ := actionEnv(t, a)
	ctl.keepMinReplicas(a, nil)
	if !ctl.Activator.isForced(keyA) {
		t.Fatal("no replica asked for below minReplicas")
	}
	b := testModel("b", 1)
	b.Spec.MinReplicas = 1
	ctl.keepMinReplicas(b, []corev1.Pod{*podOf(b, "b-1", v1alpha1.RoleReplica, false)})
	if ctl.Activator.isForced(types.NamespacedName{Namespace: "ml", Name: "b"}) {
		t.Fatal("a starting replica was not counted")
	}
}

func TestReadiness(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.NodeName = ""
	ctl, _, ctx := actionEnv(t, a)
	r, err := ctl.Activator.Readiness(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if n1 := r["n1"]; n1.Source != v1alpha1.ReadyFromDisk || n1.Seconds == "" || n1.FreeGPUs != 2 {
		t.Fatalf("n1: %+v", n1)
	}
	if n2 := r["n2"]; n2.Source != v1alpha1.ReadyAfterBuild || n2.Seconds == "" {
		t.Fatalf("n2: %+v", n2)
	}
}
