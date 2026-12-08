package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

func testModel(name string, gpus int64) *v1alpha1.Model {
	rc := "kybernate"
	m := &v1alpha1.Model{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: name, UID: types.UID(name + "-uid")},
		Spec: v1alpha1.ModelSpec{
			NodeName: "n1", MaxReplicas: 1, MaxStandby: 2, Priority: 1,
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				RuntimeClassName: &rc,
				Containers: []corev1.Container{{Name: "vllm", Image: "vllm", Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{ResourceName: *resource.NewQuantity(gpus, resource.DecimalSI)},
				}}},
			}},
		},
	}
	hash := templateHash(m)
	m.Status = v1alpha1.ModelStatus{Phase: v1alpha1.ModelReady, TemplateHash: hash, Nodes: []v1alpha1.ModelNode{
		{Name: "n1", Phase: v1alpha1.ModelReady, Image: buildPodName(m, hash, "n1"), TemplateHash: hash},
	}}
	return m
}

// imageOf is the image of the model on n1.
func imageOf(m *v1alpha1.Model) string {
	img, _ := readyOn(m, "n1")
	return img
}

func podOf(m *v1alpha1.Model, name string, role v1alpha1.ReplicaRole, ready bool) *corev1.Pod {
	p := newPod(m, role, m.Status.TemplateHash, imageOf(m), "n1")
	p.Name = name
	p.Status.Phase = corev1.PodRunning
	p.Status.PodIP = "10.0.0.1"
	st := corev1.ConditionFalse
	if ready {
		st = corev1.ConditionTrue
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: st}}
	return p
}

func workloadOf(name string, phase v1alpha1.WorkloadPhase, leased ...string) *v1alpha1.GPUWorkload {
	return &v1alpha1.GPUWorkload{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: name},
		Status: v1alpha1.GPUWorkloadStatus{Phase: phase, NodeName: "n1",
			Containers: []v1alpha1.ContainerLease{{Name: "vllm", GPUCount: int32(len(leased)), LeasedGPUs: leased}}},
	}
}

// readyNode is a ready node with slots of Kybernate's GPU resource.
func readyNode(name string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name},
		Status: corev1.NodeStatus{
			Allocatable: corev1.ResourceList{ResourceName: *resource.NewQuantity(16, resource.DecimalSI)},
			Conditions:  []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
		}}
}

func newClient(t *testing.T, objs ...client.Object) client.Client {
	objs = append(objs, readyNode("n1"))
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).
		WithStatusSubresource(&v1alpha1.Model{}, &v1alpha1.GPUWorkload{}, &v1alpha1.GPUNode{}, &corev1.Pod{}).
		WithIndex(&corev1.Pod{}, "spec.nodeName", func(o client.Object) []string { return []string{o.(*corev1.Pod).Spec.NodeName} }).
		Build()
}

// The node agent and the kubelet, simulated: deleted pods free their GPUs,
// workloads set to Running become ready pods.
func simulate(ctx context.Context, c client.Client) {
	for ctx.Err() == nil {
		ws := &v1alpha1.GPUWorkloadList{}
		_ = c.List(ctx, ws)
		n := &v1alpha1.GPUNode{}
		_ = c.Get(ctx, types.NamespacedName{Name: "n1"}, n)
		for i, g := range n.Status.GPUs {
			if g.LeasedTo == nil {
				continue
			}
			p := &corev1.Pod{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: g.LeasedTo.Namespace, Name: g.LeasedTo.Name}, p); apierrors.IsNotFound(err) {
				n.Status.GPUs[i].LeasedTo = nil
				_ = c.Status().Update(ctx, n)
			}
		}
		for i := range ws.Items {
			w := &ws.Items[i]
			if w.Spec.State == v1alpha1.WorkloadRunning && w.Status.Phase == v1alpha1.PhaseSuspended {
				w.Status.Phase = v1alpha1.PhaseRunning
				_ = c.Status().Update(ctx, w)
				p := &corev1.Pod{}
				if c.Get(ctx, client.ObjectKeyFromObject(w), p) == nil {
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
					_ = c.Status().Update(ctx, p)
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A request for model a, whose GPUs model b holds with an idle replica:
// the replica of b is drained and ended, and a standby of a resumes.
func TestActivationEndsAnIdleReplicaAndResumesAStandby(t *testing.T) {
	a, b := testModel("a", 2), testModel("b", 2)
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{GPUs: []v1alpha1.GPU{
		{UUID: "GPU-0", State: v1alpha1.GPUStateReserved, LeasedTo: &v1alpha1.PodReference{Namespace: "ml", Name: "b-1"}},
		{UUID: "GPU-1", State: v1alpha1.GPUStateReserved, LeasedTo: &v1alpha1.PodReference{Namespace: "ml", Name: "b-1"}},
	}}}
	c := newClient(t, a, b, node,
		podOf(b, "b-1", v1alpha1.RoleReplica, true), workloadOf("b-1", v1alpha1.PhaseRunning, "GPU-0", "GPU-1"),
		podOf(a, "a-s1", v1alpha1.RoleStandby, false), workloadOf("a-s1", v1alpha1.PhaseSuspended),
	)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go simulate(ctx, c)

	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 1, QueueTimeout: 10 * time.Second, HasImage: true}, nil)
	keyB := types.NamespacedName{Namespace: "ml", Name: "b"}
	r.SetModel(router.ModelConfig{Key: keyB, Names: []string{"b"}, PerReplica: 4, MaxReplicas: 1, HasImage: true}, []router.Endpoint{{Pod: "b-1", Node: "n1", Addr: "x:1", Ready: true}})
	go func() { _, _ = r.Acquire(ctx, keyA) }()
	for need, _ := r.NeedsReplica(keyA); !need; need, _ = r.NeedsReplica(keyA) {
		time.Sleep(time.Millisecond)
	}

	act := &Activator{Client: c, Router: r, Log: quiet(), Poll: 5 * time.Millisecond, DrainTimeout: time.Second}
	if err := act.activate(ctx, "n1", keyA, true); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "b-1"}, &corev1.Pod{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the idle replica of b is still there: %v", err)
	}
	p := &corev1.Pod{}
	_ = c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "a-s1"}, p)
	if roleOf(p) != v1alpha1.RoleReplica {
		t.Fatalf("the standby did not become a replica: %v", p.Labels)
	}
	m := &v1alpha1.Model{}
	_ = c.Get(ctx, keyA, m)
	if la := m.Status.LastActivation; la == nil || la.Source != v1alpha1.SourceStandby || len(la.Evicted) != 1 || la.Evicted[0] != "ml/b-1" {
		t.Fatalf("last activation %+v", m.Status.LastActivation)
	}
}

// Without a standby, the replica is restored from the image.
func TestActivationRestoresFromTheImage(t *testing.T) {
	a := testModel("a", 1)
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{GPUs: []v1alpha1.GPU{
		{UUID: "GPU-0", State: v1alpha1.GPUStateReserved},
	}}}
	c := newClient(t, a, node)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 1, QueueTimeout: 10 * time.Second, HasImage: true}, nil)
	go func() { _, _ = r.Acquire(ctx, keyA) }()
	for need, _ := r.NeedsReplica(keyA); !need; need, _ = r.NeedsReplica(keyA) {
		time.Sleep(time.Millisecond)
	}
	// The kubelet: the new pod becomes ready.
	go func() {
		for ctx.Err() == nil {
			pods := &corev1.PodList{}
			_ = c.List(ctx, pods)
			for i := range pods.Items {
				p := &pods.Items[i]
				if p.Annotations[annotationRestoreFrom] == imageOf(a) && p.Status.Phase == "" {
					p.Status.Phase = corev1.PodRunning
					p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
					_ = c.Status().Update(ctx, p)
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	act := &Activator{Client: c, Router: r, Log: quiet(), Poll: 5 * time.Millisecond}
	if err := act.activate(ctx, "n1", keyA, true); err != nil {
		t.Fatal(err)
	}
	pods := &corev1.PodList{}
	_ = c.List(ctx, pods)
	if len(pods.Items) != 1 || roleOf(&pods.Items[0]) != v1alpha1.RoleReplica || pods.Items[0].Spec.NodeName != "n1" ||
		pods.Items[0].Annotations[annotationStandby] != "" {
		t.Fatalf("pods %+v", pods.Items)
	}
	m := &v1alpha1.Model{}
	_ = c.Get(ctx, keyA, m)
	if m.Status.LastActivation == nil || m.Status.LastActivation.Source != v1alpha1.SourceImage {
		t.Fatalf("last activation %+v", m.Status.LastActivation)
	}
}

// An idle replica goes before a busy one.
func TestMakeRoomPrefersIdleReplicas(t *testing.T) {
	b, d := testModel("b", 1), testModel("d", 1)
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{GPUs: []v1alpha1.GPU{
		{UUID: "GPU-0", State: v1alpha1.GPUStateReserved, LeasedTo: &v1alpha1.PodReference{Namespace: "ml", Name: "b-1"}},
		{UUID: "GPU-1", State: v1alpha1.GPUStateReserved, LeasedTo: &v1alpha1.PodReference{Namespace: "ml", Name: "d-1"}},
	}}}
	c := newClient(t, b, d, node,
		podOf(b, "b-1", v1alpha1.RoleReplica, true), workloadOf("b-1", v1alpha1.PhaseRunning, "GPU-0"),
		podOf(d, "d-1", v1alpha1.RoleReplica, true), workloadOf("d-1", v1alpha1.PhaseRunning, "GPU-1"))
	r := router.New()
	keyB, keyD := types.NamespacedName{Namespace: "ml", Name: "b"}, types.NamespacedName{Namespace: "ml", Name: "d"}
	r.SetModel(router.ModelConfig{Key: keyB, Names: []string{"b"}, PerReplica: 4, MaxReplicas: 1}, []router.Endpoint{{Pod: "b-1", Node: "n1", Addr: "x:1", Ready: true}})
	r.SetModel(router.ModelConfig{Key: keyD, Names: []string{"d"}, PerReplica: 4, MaxReplicas: 1}, []router.Endpoint{{Pod: "d-1", Node: "n1", Addr: "x:2", Ready: true}})
	ctx := context.Background()
	busy, _ := r.Acquire(ctx, keyB)
	defer busy.Done()
	act := &Activator{Client: c, Router: r, Log: quiet()}
	ended, err := act.makeRoom(ctx, "n1", keyA, 1, true)
	if err != nil || len(ended) != 1 || ended[0] != "ml/d-1" {
		t.Fatalf("ended %v, %v; want the idle ml/d-1", ended, err)
	}
	// For a further replica, busy replicas of other models are not ended.
	if _, err := act.makeRoom(ctx, "n1", keyA, 2, false); err == nil {
		t.Fatal("a busy replica was ended for a further replica")
	}
}

func TestNewPodRoles(t *testing.T) {
	m := testModel("a", 2)
	m.Spec.Template.Spec.NodeSelector = map[string]string{"x": "y"}
	b := newPod(m, v1alpha1.RoleBuild, "0123456789", "", "n1")
	if !strings.HasPrefix(b.Name, "a-01234567-auid-") || b.Annotations[annotationKeepImage] != "true" || b.Annotations[annotationRestoreFrom] != "" || b.Spec.NodeName != "n1" || b.Spec.NodeSelector != nil {
		t.Fatalf("build pod %+v", b.ObjectMeta)
	}
	s := newPod(m, v1alpha1.RoleStandby, "0123456789", "a-01234567-auid", "n1")
	if s.Annotations[annotationStandby] != "true" || s.Annotations[annotationRestoreFrom] != "a-01234567-auid" || len(s.Spec.ReadinessGates) != 1 {
		t.Fatalf("standby pod %+v %+v", s.ObjectMeta, s.Spec.ReadinessGates)
	}
	if len(s.OwnerReferences) != 1 || s.OwnerReferences[0].Name != "a" {
		t.Fatalf("owner %+v", s.OwnerReferences)
	}
	if templateHash(m) == templateHash(testModel("a", 1)) {
		t.Fatal("the hash ignores the template")
	}
	other := testModel("a", 2)
	other.Spec.NodeName = "n2"
	if templateHash(testModel("a", 2)) != templateHash(other) {
		t.Fatal("the hash depends on the node")
	}
	if buildPodName(m, "0123456789", "n1") == buildPodName(m, "0123456789", "n2") {
		t.Fatal("build pods of two nodes have the same name")
	}
}

// A replica is created only when the node has slots for it: an ended
// replica counts until its pod is gone.
func TestActivationWaitsForSlots(t *testing.T) {
	a := testModel("a", 2)
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{GPUs: []v1alpha1.GPU{
		{UUID: "GPU-0", State: v1alpha1.GPUStateReserved}, {UUID: "GPU-1", State: v1alpha1.GPUStateReserved},
	}}}
	ending := podOf(testModel("b", 15), "b-1", v1alpha1.RoleReplica, false)
	c := newClient(t, a, node, ending)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	act := &Activator{Client: c, Router: router.New(), Log: quiet(), Poll: 5 * time.Millisecond}
	if ok, _ := act.slotsFree(ctx, "n1", 2); ok {
		t.Fatal("15 of 16 slots taken, yet 2 reported free")
	}
	// A pod being deleted still counts.
	terminating := ending.DeepCopy()
	terminating.Finalizers = []string{"test"}
	terminating.ResourceVersion = ""
	_ = c.Delete(ctx, ending)
	if err := c.Create(ctx, terminating); err != nil {
		t.Fatal(err)
	}
	_ = c.Delete(ctx, terminating)
	if ok, _ := act.slotsFree(ctx, "n1", 2); ok {
		t.Fatal("the slots of a pod being deleted were counted as free")
	}
	go func() {
		time.Sleep(50 * time.Millisecond)
		p := &corev1.Pod{}
		if c.Get(ctx, client.ObjectKeyFromObject(terminating), p) == nil {
			p.Finalizers = nil
			_ = c.Update(ctx, p)
		}
	}()
	if err := act.waitSlots(ctx, "n1", 2); err != nil {
		t.Fatalf("slots not seen free after the pod went: %v", err)
	}
}

// An image written by a build whose result was not recorded is taken over.
func TestControllerAdoptsAWrittenImage(t *testing.T) {
	m := testModel("a", 1)
	hash := m.Status.TemplateHash
	m.Status = v1alpha1.ModelStatus{}
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}, Status: v1alpha1.GPUNodeStatus{
		Images: []v1alpha1.DiskImage{{Namespace: "ml", Pod: buildPodName(m, hash, "n1"), Container: "vllm", SizeBytes: 1, Kept: true}},
	}}
	c := &Controller{Client: newClient(t, m, node), Log: quiet(), failed: map[buildKey]*buildFailure{}}
	ns := &v1alpha1.ModelNode{Name: "n1"}
	if !c.adoptImage(context.Background(), m, hash, ns) {
		t.Fatal("the written image was not taken over")
	}
	if ns.Image != buildPodName(m, hash, "n1") || ns.Phase != v1alpha1.ModelReady || ns.TemplateHash != hash {
		t.Fatalf("node status %+v", ns)
	}
	// An image of another template is not taken.
	m2 := testModel("a", 2)
	m2.Status = v1alpha1.ModelStatus{}
	if c.adoptImage(context.Background(), m2, templateHash(m2), &v1alpha1.ModelNode{Name: "n1"}) {
		t.Fatal("an image of another template was taken over")
	}
}

// An image the node no longer lists is forgotten after a grace period, so
// that the node builds again.
func TestControllerForgetsAnImageGoneFromTheNode(t *testing.T) {
	m := testModel("a", 1)
	hash := m.Status.TemplateHash
	image := buildPodName(m, hash, "n1")
	node := &v1alpha1.GPUNode{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	c := &Controller{Client: newClient(t, m, node), Log: quiet()}
	bk := buildKey{client.ObjectKeyFromObject(m), "n1"}
	defer func(g time.Duration) { imageGoneGrace = g }(imageGoneGrace)
	imageGoneGrace = time.Hour
	if c.imageGone(context.Background(), bk, image) {
		t.Fatal("an image missing for a moment counts as gone")
	}
	imageGoneGrace = 0
	if !c.imageGone(context.Background(), bk, image) {
		t.Fatal("an image missing beyond the grace period does not count as gone")
	}
	// A listed image is never gone.
	node.Status.Images = []v1alpha1.DiskImage{{Namespace: "ml", Pod: image, Container: "vllm", SizeBytes: 1, Kept: true}}
	c.Client = newClient(t, m, node)
	if c.imageGone(context.Background(), bk, image) {
		t.Fatal("a listed image counts as gone")
	}
}

// Models of the same name and template get images of their own.
func TestBuildPodNamesDifferPerModel(t *testing.T) {
	a, b := testModel("llm", 1), testModel("llm", 1)
	b.UID = "other-uid"
	h := templateHash(a)
	if buildPodName(a, h, "n1") == buildPodName(b, h, "n1") {
		t.Fatalf("both models build %s", buildPodName(a, h, "n1"))
	}
	long := testModel(strings.Repeat("x", 63), 1)
	if n := buildPodName(long, h, "n1"); len(n) > 63 {
		t.Fatalf("name %q longer than 63", n)
	}
}

// A replica left suspended by a start that was cut short resumes.
func TestControllerResumesStrandedReplicas(t *testing.T) {
	a := testModel("a", 1)
	p := podOf(a, "a-1", v1alpha1.RoleReplica, false)
	p.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
	w := workloadOf("a-1", v1alpha1.PhaseSuspended)
	w.Spec.State = v1alpha1.WorkloadSuspended
	c := newClient(t, a, p, w)
	ctl := &Controller{Client: c, Log: quiet()}
	ctl.resumeStrandedReplicas(context.Background(), a, []corev1.Pod{*p})
	got := &v1alpha1.GPUWorkload{}
	_ = c.Get(context.Background(), client.ObjectKeyFromObject(w), got)
	if got.Spec.State != v1alpha1.WorkloadRunning {
		t.Fatalf("state %q, want Running", got.Spec.State)
	}
}

func TestWantStandby(t *testing.T) {
	m := testModel("a", 1)
	for _, c := range []struct{ plan, min, max, want int32 }{
		{plan: 1, min: 0, max: 0, want: 0},
		{plan: 3, min: 0, max: 2, want: 2},
		{plan: 0, min: 1, max: 0, want: 1},
		{plan: 1, min: 0, max: 2, want: 1},
	} {
		m.Status.Nodes[0].Plan.Standby, m.Spec.MinStandby, m.Spec.MaxStandby = c.plan, c.min, c.max
		if got := wantStandby(m, "n1"); got != c.want {
			t.Errorf("plan %d min %d max %d: %d, want %d", c.plan, c.min, c.max, got, c.want)
		}
	}
}
