package gateway

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

// gpuNode is a GPUNode with a pool of the given size, free GPUs first.
func gpuNode(name string, pool, leased int) *v1alpha1.GPUNode {
	n := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: name}}
	for i := range pool {
		g := v1alpha1.GPU{UUID: name + "-GPU-" + string(rune('0'+i)), State: v1alpha1.GPUStateReserved}
		if i >= pool-leased {
			g.LeasedTo = &v1alpha1.PodReference{Namespace: "ml", Name: "other"}
		}
		n.Status.GPUs = append(n.Status.GPUs, g)
	}
	return n
}

func TestPlacement(t *testing.T) {
	cordoned, tainted, notReady, labeled := readyNode("n2"), readyNode("n3"), readyNode("n4"), readyNode("n5")
	cordoned.Spec.Unschedulable = true
	tainted.Spec.Taints = []corev1.Taint{{Key: "dedicated", Value: "training", Effect: corev1.TaintEffectNoSchedule}}
	notReady.Status.Conditions = nil
	labeled.Labels = map[string]string{"pool": "inference"}
	c := newClient(t, gpuNode("n1", 2, 0), gpuNode("n2", 2, 0), gpuNode("n3", 2, 0), gpuNode("n4", 2, 0), gpuNode("n5", 2, 0),
		gpuNode("small", 1, 0), readyNode("small"), cordoned, tainted, notReady, labeled)
	ctx := context.Background()
	reasons := func(m *v1alpha1.Model) map[string]string {
		ps, err := placement(ctx, c, m)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, p := range ps {
			out[p.Name] = p.Unavailable
		}
		return out
	}
	m := testModel("a", 2)
	m.Spec.NodeName = ""
	got := reasons(m)
	if len(got) != 5 || got["n1"] != "" || got["n5"] != "" || got["n2"] == "" || got["n3"] == "" || got["n4"] == "" {
		t.Fatalf("all nodes: %v", got)
	}
	// A pool too small keeps a node out, unless it is named.
	m.Spec.Placement.NodeNames = []string{"small", "n1"}
	if got := reasons(m); len(got) != 2 || got["small"] == "" || got["n1"] != "" {
		t.Fatalf("named nodes: %v", got)
	}
	m.Spec.Placement.NodeNames = nil
	m.Spec.Placement.NodeSelector = map[string]string{"pool": "inference"}
	if got := reasons(m); len(got) != 1 || got["n5"] != "" {
		t.Fatalf("selector: %v", got)
	}
	// A toleration lets the model onto the tainted node.
	m.Spec.Placement.NodeSelector = nil
	m.Spec.Template.Spec.Tolerations = []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "training"}}
	if got := reasons(m); got["n3"] != "" {
		t.Fatalf("toleration: %v", got)
	}
}

func TestStandbysAreSharedOverNodes(t *testing.T) {
	m := testModel("a", 1)
	m.Status.Nodes = append(m.Status.Nodes, v1alpha1.ModelNode{Name: "n2", Phase: v1alpha1.ModelReady, Image: "x", TemplateHash: m.Status.TemplateHash})
	m.Spec.MinStandby, m.Spec.MaxStandby = 1, 3
	if a, b := wantStandby(m, "n1"), wantStandby(m, "n2"); a != 1 || b != 0 {
		t.Fatalf("minimum 1 on two nodes: %d %d", a, b)
	}
	m.Status.Nodes[0].Plan.Standby, m.Status.Nodes[1].Plan.Standby = 5, 5
	if a, b := wantStandby(m, "n1"), wantStandby(m, "n2"); a != 2 || b != 1 {
		t.Fatalf("maximum 3 on two nodes: %d %d", a, b)
	}
	if got := wantStandby(m, "n3"); got != 0 {
		t.Fatalf("a node without image: %d", got)
	}
}

// With an idle replica of another model on n1 and free GPUs on n2, the
// replica goes to n2 and nothing is ended.
func TestScheduleChoosesTheNodeWithFreeGPUs(t *testing.T) {
	a, b := testModel("a", 1), testModel("b", 1)
	a.Spec.NodeName = ""
	a.Status.Nodes = append(a.Status.Nodes, v1alpha1.ModelNode{Name: "n2", Phase: v1alpha1.ModelReady, Image: buildPodName(a, a.Status.TemplateHash, "n2"), TemplateHash: a.Status.TemplateHash})
	n1 := gpuNode("n1", 1, 0)
	n1.Status.GPUs[0].LeasedTo = &v1alpha1.PodReference{Namespace: "ml", Name: "b-1"}
	c := newClient(t, a, b, n1, gpuNode("n2", 1, 0), readyNode("n2"),
		podOf(b, "b-1", v1alpha1.RoleReplica, true), workloadOf("b-1", v1alpha1.PhaseRunning, "n1-GPU-0"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, QueueTimeout: 5 * time.Second, HasImage: true}, nil)
	keyB := types.NamespacedName{Namespace: "ml", Name: "b"}
	r.SetModel(router.ModelConfig{Key: keyB, Names: []string{"b"}, PerReplica: 4, MaxReplicas: 1, HasImage: true}, []router.Endpoint{{Pod: "b-1", Node: "n1", Addr: "x:1", Ready: true}})
	act := &Activator{Client: c, Router: r, Log: quiet(), Poll: 5 * time.Millisecond}
	choices, err := act.place(ctx, keyA, taskFirst)
	if err != nil || len(choices) != 2 || choices[0].Node != "n2" || choices[1].Node != "n1" {
		t.Fatalf("choices %+v, %v", choices, err)
	}
	// Queued on n2, not on n1.
	go func() { _, _ = r.Acquire(ctx, keyA) }()
	for need, _ := r.NeedsReplica(keyA); !need; need, _ = r.NeedsReplica(keyA) {
		time.Sleep(time.Millisecond)
	}
	act.Schedule(ctx, keyA, taskFirst)
	for act.queued("n2") == 0 {
		if ctx.Err() != nil {
			t.Fatal("nothing queued on n2")
		}
		time.Sleep(time.Millisecond)
	}
	if act.queued("n1") != 0 {
		t.Fatal("a start was queued on n1 too")
	}
}

// When no node with an image has room, the scheduler asks for a build on
// a node without one.
func TestScheduleAsksForABuild(t *testing.T) {
	a := testModel("a", 1)
	a.Spec.NodeName = ""
	n1 := gpuNode("n1", 1, 1)
	c := newClient(t, a, n1, gpuNode("n2", 1, 0), readyNode("n2"))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, QueueTimeout: 5 * time.Second, HasImage: true}, nil)
	go func() { _, _ = r.Acquire(ctx, keyA) }()
	for need, _ := r.NeedsReplica(keyA); !need; need, _ = r.NeedsReplica(keyA) {
		time.Sleep(time.Millisecond)
	}
	poked := make(chan types.NamespacedName, 1)
	act := &Activator{Client: c, Router: r, Log: quiet(), OnDone: func(k types.NamespacedName) { poked <- k }}
	act.Schedule(ctx, keyA, taskFirst)
	select {
	case <-poked:
	case <-ctx.Done():
		t.Fatal("no build asked for")
	}
	if !act.BuildWanted(keyA, "n2") || act.BuildWanted(keyA, "n1") {
		t.Fatal("the build should go to n2")
	}
}
