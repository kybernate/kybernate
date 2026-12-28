package build

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

func builder(c client.Client) *Builder {
	return &Builder{Client: c, HTTP: &http.Client{Timeout: 10 * time.Second}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Poll: 10 * time.Millisecond}
}

func clientWith(objs ...client.Object) client.Client {
	scheme := k8sruntime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).WithStatusSubresource(&v1alpha1.GPUWorkload{}).Build()
}

func buildPod(ready corev1.ConditionStatus) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "b", UID: "new", Annotations: map[string]string{"kybernate.io/keep-image": "true"}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}},
	}
}

func workload(owner types.UID, state v1alpha1.WorkloadState, phase v1alpha1.WorkloadPhase) *v1alpha1.GPUWorkload {
	return &v1alpha1.GPUWorkload{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "b", OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: "b", UID: owner}}},
		Spec:       v1alpha1.GPUWorkloadSpec{State: state},
		Status:     v1alpha1.GPUWorkloadStatus{Phase: phase, Image: "b"},
	}
}

// The server of a model must neither lead the gateway to other addresses
// nor write its answers into the status of the Model.
func TestWarmUpFollowsNoRedirectsAndKeepsAnswers(t *testing.T) {
	var reached atomic.Int32
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Add(1) }))
	defer internal.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internal.URL+"/admin", http.StatusTemporaryRedirect)
	}))
	defer redirect.Close()
	b := builder(nil)
	if err := b.warmUp(context.Background(), redirect.URL, "m", 10, Options{Requests: 1}); err == nil {
		t.Error("a redirect passed for a warm-up")
	}
	if _, err := b.model(context.Background(), redirect.URL); err == nil {
		t.Error("a redirect passed for the list of models")
	}
	_, _, _ = b.inFlight(context.Background(), redirect.URL)
	if reached.Load() != 0 {
		t.Errorf("%d requests followed the redirect", reached.Load())
	}
	secret := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "secret text", http.StatusForbidden) }))
	defer secret.Close()
	if err := b.warmUp(context.Background(), secret.URL, "m", 10, Options{Requests: 1}); err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "403") {
		t.Errorf("error %v", err)
	}
}

func TestWarmUpLimitsItsOptions(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { _, _ = io.Copy(io.Discard, r.Body) }))
	defer srv.Close()
	b := builder(nil)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for _, n := range []int{-60_000_000, 0, 1 << 31} {
		if err := b.warmUp(context.Background(), srv.URL, "m", n, Options{Output: -1, Requests: -1, Concurrency: -1}); err != nil {
			t.Error(err)
		}
	}
	runtime.ReadMemStats(&after)
	if mib := (after.TotalAlloc - before.TotalAlloc) >> 20; mib > 100 {
		t.Errorf("%d MiB allocated", mib)
	}
}

// A panic fails the build, not the gateway.
func TestBuildSurvivesAPanic(t *testing.T) {
	b := builder(nil) // no client: the first read panics
	if _, err := b.Build(context.Background(), Options{Namespace: "ml", Pod: "b"}); err == nil {
		t.Fatal("no error")
	}
}

// After a restart of the gateway, a build whose pod is on disk already
// finishes, although the pod never becomes ready again.
func TestBuildFinishesAnImageThatWasAskedFor(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	b := builder(clientWith(buildPod(corev1.ConditionFalse), workload("new", v1alpha1.WorkloadDisk, v1alpha1.PhaseDisk)))
	res, err := b.Build(ctx, Options{Namespace: "ml", Pod: "b"})
	if err != nil || res.Image != "b" || !res.Resumed {
		t.Fatalf("%+v %v", res, err)
	}
}

// The GPUWorkload of an earlier pod of the same name says nothing about
// the new pod.
func TestBuildIgnoresTheWorkloadOfAnEarlierPod(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	b := builder(clientWith(buildPod(corev1.ConditionFalse), workload("old", v1alpha1.WorkloadDisk, v1alpha1.PhaseDisk)))
	if res, err := b.Build(ctx, Options{Namespace: "ml", Pod: "b"}); err == nil {
		t.Fatalf("took the old image: %+v", res)
	}
}
