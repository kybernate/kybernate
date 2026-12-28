package gateway

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
	"github.com/kybernate/kybernate/internal/gateway/router"
	"github.com/kybernate/kybernate/internal/registry"
	"github.com/kybernate/kybernate/internal/registry/registrytest"
)

func profiled(name, profile string) *v1alpha1.GPUNode {
	n := gpuNode(name, 1, 0)
	n.Status.Profile = &v1alpha1.NodeProfile{Hash: profile, Complete: true}
	return n
}

func registryController(t *testing.T, objs ...client.Object) (*Controller, client.Client, *registry.Client, *registrytest.Registry) {
	t.Helper()
	reg := registrytest.New()
	t.Cleanup(reg.Close)
	rc, err := registry.New(registry.Config{Repository: reg.Host() + "/kyb", PlainHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	c := newClient(t, objs...)
	r := router.New()
	ctl := &Controller{Client: c, Router: r, Activator: &Activator{Client: c, Router: r, Log: quiet()}, Log: quiet(), Registry: rc,
		ctx: context.Background(), builds: map[buildKey]string{}, failed: map[buildKey]*buildFailure{}}
	return ctl, c, rc, reg
}

// pushImage puts an image of the model for the profile into the registry.
func pushImage(t *testing.T, rc *registry.Client, m *v1alpha1.Model, profile string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "vllm"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "vllm", "pages-1.img"), []byte("pages of "+templateHash(m)), 0o600)
	ref := rc.ModelRef(m.Namespace, m.Name, templateHash(m), profile)
	if _, err := rc.Push(context.Background(), dir, ref, map[string]string{registry.AnnotationProfile: profile}, nil); err != nil {
		t.Fatal(err)
	}
	return ref
}

func fetchesOf(t *testing.T, c client.Client, node string) []v1alpha1.ImageFetch {
	t.Helper()
	n := &v1alpha1.GPUNode{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: node}, n); err != nil {
		t.Fatal(err)
	}
	return n.Spec.FetchImages
}

func setNodeStatus(t *testing.T, c client.Client, node string, change func(*v1alpha1.GPUNodeStatus)) {
	t.Helper()
	n := &v1alpha1.GPUNode{}
	if err := c.Get(context.Background(), types.NamespacedName{Name: node}, n); err != nil {
		t.Fatal(err)
	}
	change(&n.Status)
	if err := c.Status().Update(context.Background(), n); err != nil {
		t.Fatal(err)
	}
}

func TestFetchInsteadOfBuild(t *testing.T) {
	m := testModel("a", 1)
	ctl, c, rc, _ := registryController(t, m, profiled("n2", "p1"), profiled("n3", "p2"))
	ctx := context.Background()
	hash := templateHash(m)
	ref := pushImage(t, rc, m, "p1")

	// n3 has another profile: it builds.
	if ctl.fetchOrWait(ctx, m, hash, &v1alpha1.ModelNode{Name: "n3"}) || ctl.Fetchable(ctx, m, "n3") {
		t.Fatal("n3 would fetch an image of another profile")
	}
	// n2 fetches.
	if !ctl.Fetchable(ctx, m, "n2") {
		t.Fatal("n2 cannot fetch")
	}
	ns := &v1alpha1.ModelNode{Name: "n2"}
	if !ctl.fetchOrWait(ctx, m, hash, ns) || ns.Phase != v1alpha1.ModelBuilding || !strings.Contains(ns.Message, "fetching") {
		t.Fatalf("n2 %+v", ns)
	}
	pod := buildPodName(m, hash, "n2")
	if fs := fetchesOf(t, c, "n2"); len(fs) != 1 || fs[0].Pod != pod || fs[0].Reference != ref || fs[0].ModelUID != m.UID {
		t.Fatalf("fetches %+v", fs)
	}
	if !ctl.Fetching(keyA, "n2") {
		t.Fatal("the fetch is not reported to the scheduler")
	}

	// The agent fetched it: the controller takes it over.
	setNodeStatus(t, c, "n2", func(s *v1alpha1.GPUNodeStatus) {
		now := metav1.Now()
		s.Images = []v1alpha1.DiskImage{{Namespace: "ml", Pod: pod, Container: "vllm", Kept: true, CreationTime: &now,
			Registry: &v1alpha1.ImageRegistry{Reference: ref, Fetched: true}}}
		s.Transfers = []v1alpha1.ImageTransfer{{Direction: v1alpha1.TransferFetch, Namespace: "ml", Pod: pod, Reference: ref,
			Phase: v1alpha1.TransferSucceeded, Seconds: "12.50"}}
	})
	ctl.Router.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 1}, nil)
	if !ctl.adoptImage(ctx, m, hash, ns) || ns.Phase != v1alpha1.ModelReady || ns.ImageSource != v1alpha1.ImageFromRegistry || ns.Image != pod {
		t.Fatalf("after the fetch %+v", ns)
	}
	if fs := fetchesOf(t, c, "n2"); len(fs) != 0 {
		t.Fatalf("the fetch stayed in the spec: %+v", fs)
	}
	var fetch float64
	ctl.Router.WithStats(keyA, func(s *demand.Stats) { fetch = s.Fetch })
	if fetch != 12.5 || ctl.Fetching(keyA, "n2") {
		t.Fatalf("fetch seconds %v", fetch)
	}
}

func TestFailedFetchFallsBackToABuild(t *testing.T) {
	m := testModel("a", 1)
	ctl, c, rc, _ := registryController(t, m, profiled("n2", "p1"))
	ctx := context.Background()
	hash := templateHash(m)
	ref := pushImage(t, rc, m, "p1")
	ns := &v1alpha1.ModelNode{Name: "n2"}
	if !ctl.fetchOrWait(ctx, m, hash, ns) {
		t.Fatal("no fetch")
	}
	pod := buildPodName(m, hash, "n2")
	setNodeStatus(t, c, "n2", func(s *v1alpha1.GPUNodeStatus) {
		s.Transfers = []v1alpha1.ImageTransfer{{Direction: v1alpha1.TransferFetch, Namespace: "ml", Pod: pod, Reference: ref,
			Phase: v1alpha1.TransferFailed, Message: "sha256 mismatch: corrupt"}}
	})
	if ctl.fetchOrWait(ctx, m, hash, ns) || !strings.Contains(ns.Message, "corrupt") {
		t.Fatalf("a failed fetch did not lead to a build: %+v", ns)
	}
	if fs := fetchesOf(t, c, "n2"); len(fs) != 0 {
		t.Fatalf("the failed fetch stayed in the spec: %+v", fs)
	}
	if ctl.Fetchable(ctx, m, "n2") || ctl.fetchOrWait(ctx, m, hash, ns) {
		t.Fatal("the failed fetch is tried again at once")
	}
}

func TestWaitForANodeWithTheSameProfile(t *testing.T) {
	m := testModel("a", 1)
	m.Status.Nodes = append(m.Status.Nodes, v1alpha1.ModelNode{Name: "n2"}, v1alpha1.ModelNode{Name: "n3", Phase: v1alpha1.ModelBuilding})
	ctl, _, _, _ := registryController(t, m, profiled("n2", "p1"), profiled("n3", "p1"), profiled("n1", "p9"))
	ctx := context.Background()
	ctl.builds[buildKey{keyA, "n3"}] = "build-pod"
	ns := &v1alpha1.ModelNode{Name: "n2"}
	if !ctl.fetchOrWait(ctx, m, templateHash(m), ns) || !strings.Contains(ns.Message, "waiting for node n3") {
		t.Fatalf("n2 did not wait for n3: %+v", ns)
	}
	delete(ctl.builds, buildKey{keyA, "n3"})
	if ctl.fetchOrWait(ctx, m, templateHash(m), ns) {
		t.Fatal("n2 waits although n3 builds no more")
	}
}

func TestPruneRegistryDeletesOlderTemplates(t *testing.T) {
	m := testModel("a", 1)
	ctl, _, rc, reg := registryController(t, m)
	pushImage(t, rc, m, "p1")
	old := m.DeepCopy()
	old.Spec.Template.Spec.Containers[0].Image = "vllm:old"
	pushImage(t, rc, old, "p1")
	if tags := reg.Tags("kyb/models/ml/a"); len(tags) != 2 {
		t.Fatalf("tags %v", tags)
	}
	ctl.pruneRegistry(m, templateHash(m))
	deadline := time.Now().Add(5 * time.Second)
	for len(reg.Tags("kyb/models/ml/a")) != 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if tags := reg.Tags("kyb/models/ml/a"); len(tags) != 1 || !strings.HasPrefix(tags[0], templateHash(m)) {
		t.Fatalf("tags after pruning %v", tags)
	}
}

func waitForTags(reg *registrytest.Registry, repo string, n int) []string {
	deadline := time.Now().Add(5 * time.Second)
	for len(reg.Tags(repo)) != n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	return reg.Tags(repo)
}

func TestADeletedModelLeavesNoImagesInTheRegistry(t *testing.T) {
	m := testModel("a", 1)
	ctl, c, rc, reg := registryController(t, m)
	pushImage(t, rc, m, "p1")
	pushImage(t, rc, m, "p2")
	if err := c.Delete(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	if _, err := ctl.Reconcile(context.Background(), reconcile.Request{NamespacedName: client.ObjectKeyFromObject(m)}); err != nil {
		t.Fatal(err)
	}
	if tags := waitForTags(reg, "kyb/models/ml/a", 0); len(tags) != 0 {
		t.Fatalf("tags after deleting the model %v", tags)
	}
}

func TestAModelCreatedAgainKeepsItsImages(t *testing.T) {
	m := testModel("a", 1)
	ctl, _, rc, reg := registryController(t, m)
	pushImage(t, rc, m, "p1")
	ctl.forgetModel(context.Background(), client.ObjectKeyFromObject(m))
	time.Sleep(200 * time.Millisecond)
	if tags := reg.Tags("kyb/models/ml/a"); len(tags) != 1 {
		t.Fatalf("tags of an existing model %v", tags)
	}
}

func TestADeletedModelForgetsTheAnswersOfTheRegistry(t *testing.T) {
	m := testModel("a", 1)
	ctl, c, rc, _ := registryController(t, m)
	ref := rc.ModelRef(m.Namespace, m.Name, templateHash(m), "p1")
	// Asked before the image was pushed: the registry has none.
	if d := ctl.resolve(context.Background(), ref); d != "" {
		t.Fatalf("digest before the push %q", d)
	}
	pushImage(t, rc, m, "p1")
	if d := ctl.resolve(context.Background(), ref); d != "" {
		t.Fatal("the answer was not kept for a minute")
	}
	if err := c.Delete(context.Background(), m); err != nil {
		t.Fatal(err)
	}
	ctl.forgetModel(context.Background(), client.ObjectKeyFromObject(m))
	ctl.mu.Lock()
	n := len(ctl.resolved)
	ctl.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d answers of the registry kept for a deleted model", n)
	}
}

func TestADeletedModelForgetsItsFetches(t *testing.T) {
	for _, failed := range []bool{false, true} {
		m := testModel("a", 1)
		ctl, c, rc, _ := registryController(t, m, profiled("n2", "p1"))
		ctx := context.Background()
		hash := templateHash(m)
		ref := pushImage(t, rc, m, "p1")
		if !ctl.fetchOrWait(ctx, m, hash, &v1alpha1.ModelNode{Name: "n2"}) {
			t.Fatal("no fetch")
		}
		other := v1alpha1.ImageFetch{Namespace: "ml", Pod: "b-pod", Reference: "r", Model: "b"}
		if !ctl.setFetch(ctx, "n2", other, true) {
			t.Fatal("no fetch of another model")
		}
		if failed {
			setNodeStatus(t, c, "n2", func(s *v1alpha1.GPUNodeStatus) {
				s.Transfers = []v1alpha1.ImageTransfer{{Direction: v1alpha1.TransferFetch, Namespace: "ml", Pod: buildPodName(m, hash, "n2"),
					Reference: ref, Phase: v1alpha1.TransferFailed}}
			})
			if ctl.fetchOrWait(ctx, m, hash, &v1alpha1.ModelNode{Name: "n2"}) {
				t.Fatal("the failed fetch goes on")
			}
		}
		ctl.forgetFetches(ctx, client.ObjectKeyFromObject(m))
		if fs := fetchesOf(t, c, "n2"); len(fs) != 1 || fs[0].Model != "b" {
			t.Fatalf("failed %v: fetches in the spec after deleting the model %+v", failed, fs)
		}
		// The same name again, with another UID.
		again := testModel("a", 1)
		again.UID = "99999-new"
		if !ctl.Fetchable(ctx, again, "n2") || !ctl.fetchOrWait(ctx, again, hash, &v1alpha1.ModelNode{Name: "n2"}) {
			t.Fatalf("failed %v: the new model does not fetch", failed)
		}
		if fs := fetchesOf(t, c, "n2"); len(fs) != 2 || fs[1].Pod != buildPodName(again, hash, "n2") {
			t.Fatalf("failed %v: the new model waits for the old fetch: %+v", failed, fs)
		}
	}
}
