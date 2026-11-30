package build

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// fakeServer answers like vLLM: one model, chat completions and metrics
// that report busy requests until the warm-up is over.
func fakeServer(t *testing.T, chats *atomic.Int32, busyPolls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"qwen"}]}`))
		case "/v1/chat/completions":
			var req struct {
				Model    string `json:"model"`
				Messages []struct {
					Content string `json:"content"`
				} `json:"messages"`
			}
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &req); err != nil || req.Model != "qwen" || len(req.Messages) != 1 {
				http.Error(w, "bad request", http.StatusBadRequest)
				return
			}
			chats.Add(1)
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"ok"}}]}`))
		case "/metrics":
			running := 0
			if busyPolls.Add(-1) >= 0 {
				running = 1
			}
			_, _ = w.Write([]byte("# HELP x\nvllm:num_requests_running{model_name=\"qwen\"} " + string(rune('0'+running)) + ".0\nvllm:num_requests_waiting{model_name=\"qwen\"} 0.0\n"))
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestBuildWarmsUpAndWritesToDisk(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "model", Annotations: map[string]string{"kybernate.io/keep-image": "true"}},
		Status:     corev1.PodStatus{PodIP: "10.0.0.1", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	w := &v1alpha1.GPUWorkload{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "model"},
		Spec: v1alpha1.GPUWorkloadSpec{State: v1alpha1.WorkloadRunning}, Status: v1alpha1.GPUWorkloadStatus{Phase: v1alpha1.PhaseRunning}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod, w).WithStatusSubresource(w).Build()

	var chats, busy atomic.Int32
	busy.Store(2)
	srv := fakeServer(t, &chats, &busy)
	defer srv.Close()

	// The node agent: once the spec asks for Disk, the image is written.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			cur := &v1alpha1.GPUWorkload{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: "model"}, cur); err == nil && cur.Spec.State == v1alpha1.WorkloadDisk && cur.Status.Phase != v1alpha1.PhaseDisk {
				cur.Status.Phase, cur.Status.Image = v1alpha1.PhaseDisk, "model"
				_ = c.Status().Update(ctx, cur)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()

	b := &Builder{Client: c, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), HTTP: srv.Client(), Poll: 10 * time.Millisecond}
	o := Options{Namespace: "ml", Pod: "model", URL: srv.URL, Inputs: []int{16, 64}, Output: 4, Requests: 3, Concurrency: 2}
	if _, err := b.Build(ctx, o); err != nil {
		t.Fatal(err)
	}
	if chats.Load() != 6 {
		t.Fatalf("%d warm-up requests, want 6", chats.Load())
	}
	if busy.Load() > 0 {
		t.Fatal("the build did not wait for the running requests")
	}
	got := &v1alpha1.GPUWorkload{}
	_ = c.Get(ctx, client.ObjectKeyFromObject(w), got)
	if got.Spec.State != v1alpha1.WorkloadDisk || got.Status.Phase != v1alpha1.PhaseDisk {
		t.Fatalf("workload %+v %+v", got.Spec, got.Status)
	}
}

func TestBuildNeedsKeepImage(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "model"},
		Status:     corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}},
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	b := &Builder{Client: c, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), HTTP: http.DefaultClient, Poll: time.Millisecond}
	if _, err := b.Build(context.Background(), Options{Namespace: "ml", Pod: "model", URL: "http://127.0.0.1:1"}); err == nil {
		t.Fatal("a pod without keep-image must be refused")
	}
}

// The warm-up leaves no connection open that the image would keep.
func TestBuildLeavesNoConnectionOpen(t *testing.T) {
	var open atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.Close {
			t.Errorf("request %s keeps its connection", r.URL.Path)
		}
		switch r.URL.Path {
		case "/v1/models":
			_, _ = w.Write([]byte(`{"data":[{"id":"m"}]}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	srv.Config.ConnState = func(_ net.Conn, s http.ConnState) {
		switch s {
		case http.StateNew:
			open.Add(1)
		case http.StateClosed, http.StateHijacked:
			open.Add(-1)
		}
	}
	srv.Start()
	defer srv.Close()
	b := &Builder{HTTP: srv.Client(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Poll: time.Millisecond}
	ctx := context.Background()
	model, err := b.model(ctx, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.warmUp(ctx, srv.URL, model, 8, Options{Output: 1, Requests: 4, Concurrency: 2}); err != nil {
		t.Fatal(err)
	}
	_, _, _ = b.inFlight(ctx, srv.URL)
	b.HTTP.CloseIdleConnections()
	deadline := time.Now().Add(2 * time.Second)
	for open.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := open.Load(); n != 0 {
		t.Fatalf("%d connections still open", n)
	}
}

func TestBuildFailsWhenThePodEnds(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: "ml", Name: "model", Annotations: map[string]string{"kybernate.io/keep-image": "true"}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(pod).Build()
	b := &Builder{Client: c, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), HTTP: http.DefaultClient, Poll: time.Millisecond}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := b.Build(ctx, Options{Namespace: "ml", Pod: "model"}); err == nil || ctx.Err() != nil {
		t.Fatalf("err %v, ctx %v: want a failure before the timeout", err, ctx.Err())
	}
}
