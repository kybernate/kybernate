package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

var keyA = types.NamespacedName{Namespace: "ml", Name: "a"}

// backend answers like an OpenAI server and streams when asked.
func backend(t *testing.T, seen *atomic.Value) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		seen.Store(string(body))
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 3 {
				_, _ = io.WriteString(w, "data: {\"i\":"+string(rune('0'+i))+"}\n\n")
				w.(http.Flusher).Flush()
				time.Sleep(20 * time.Millisecond)
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}]}`)
	}))
}

func setup(t *testing.T, addr string, ready bool) (*Router, *httptest.Server) {
	r := NewRouter()
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a", "alias"}, PerReplica: 4, MaxReplicas: 1, MaxQueue: 2, QueueTimeout: time.Second, HasImage: true},
		[]Endpoint{{Pod: "a-1", Addr: addr, Ready: ready}})
	srv := httptest.NewServer(&Proxy{Router: r, Log: quiet()})
	t.Cleanup(srv.Close)
	return r, srv
}

func TestProxyForwardsByModelName(t *testing.T) {
	var seen atomic.Value
	be := backend(t, &seen)
	defer be.Close()
	r, srv := setup(t, strings.TrimPrefix(be.URL, "http://"), true)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"alias","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "hi") || seen.Load() != `{"model":"alias","messages":[]}` {
		t.Fatalf("status %d body %s seen %v", resp.StatusCode, b, seen.Load())
	}
	// The proxy releases the replica right after the response is sent.
	deadline := time.Now().Add(2 * time.Second)
	for u, _ := r.Usage(keyA); u.Pods[0].Inflight != 0; u, _ = r.Usage(keyA) {
		if time.Now().After(deadline) {
			t.Fatalf("request not released: %+v", u)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProxyStreamsAndFlushes(t *testing.T) {
	var seen atomic.Value
	be := backend(t, &seen)
	defer be.Close()
	_, srv := setup(t, strings.TrimPrefix(be.URL, "http://"), true)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"a","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	first := make([]byte, 64)
	start := time.Now()
	n, _ := resp.Body.Read(first)
	if !strings.HasPrefix(string(first[:n]), "data: {\"i\":0}") || time.Since(start) > 50*time.Millisecond {
		t.Fatalf("first event %q after %v", first[:n], time.Since(start))
	}
	rest, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(rest), "[DONE]") {
		t.Fatalf("stream ended early: %q", rest)
	}
}

func TestProxyReadsTheModelOfMultipartRequests(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write([]byte("RIFF...."))
	_ = mw.WriteField("model", "alias")
	_ = mw.Close()
	name, err := modelOf(mw.FormDataContentType(), buf.Bytes())
	if err != nil || name != "alias" {
		t.Fatalf("model %q, %v", name, err)
	}
}

func TestProxyErrors(t *testing.T) {
	_, srv := setup(t, "", false)
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"model":"missing"}`, http.StatusNotFound},
		{`{"messages":[]}`, http.StatusBadRequest},
		{`{"model":"a"}`, http.StatusServiceUnavailable}, // no replica within the queue timeout
	} {
		resp, err := http.Post(srv.URL+"/v1/completions", "application/json", strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		_ = resp.Body.Close()
		if resp.StatusCode != c.code || e.Error.Message == "" {
			t.Errorf("%s: status %d, error %q, want %d", c.body, resp.StatusCode, e.Error.Message, c.code)
		}
	}
	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(b), `"id":"a"`) || !strings.Contains(string(b), `"id":"alias"`) {
		t.Fatalf("models: %s", b)
	}
}

// A request for a model without a replica waits, asks for one and goes to
// the replica once it is ready.
func TestRouterQueuesUntilAReplicaIsReady(t *testing.T) {
	r := NewRouter()
	cfg := ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 4, MaxReplicas: 2, MaxQueue: 1, QueueTimeout: 5 * time.Second, HasImage: true}
	r.SetModel(cfg, nil)
	demands := make(chan bool, 10)
	r.Demand = func(_ types.NamespacedName, first bool) { demands <- first }
	got := make(chan *Ticket, 1)
	go func() {
		tk, err := r.Acquire(context.Background(), keyA)
		if err != nil {
			t.Error(err)
		}
		got <- tk
	}()
	if first := <-demands; !first {
		t.Fatal("the demand should be for a first replica")
	}
	// The queue holds one request.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Acquire(ctx, keyA); err != ErrQueueFull {
		t.Fatalf("second request: %v, want a full queue", err)
	}
	if need, first := r.NeedsReplica(keyA); !need || !first {
		t.Fatalf("needs replica %v first %v", need, first)
	}
	r.SetModel(cfg, []Endpoint{{Pod: "a-1", Addr: "10.0.0.1:8000", Ready: true}})
	select {
	case tk := <-got:
		if tk.Pod != "a-1" || !tk.Cold {
			t.Fatalf("ticket %+v", tk)
		}
		tk.Done()
	case <-time.After(2 * time.Second):
		t.Fatal("the request was not routed to the new replica")
	}
}

func TestRouterDrainWaitsForRequests(t *testing.T) {
	r := NewRouter()
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 1}, []Endpoint{{Pod: "a-1", Addr: "x:1", Ready: true}})
	tk, err := r.Acquire(context.Background(), keyA)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- r.Drain(context.Background(), keyA, "a-1") }()
	select {
	case err := <-done:
		t.Fatalf("drained with a request in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	// No new request goes to a draining replica.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := r.Acquire(ctx, keyA); err == nil {
		t.Fatal("a request went to a draining replica")
	}
	tk.Done()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("drain did not end after the request")
	}
}

// A busy replica asks for another one while still serving.
func TestRouterAsksForMoreWhenBusy(t *testing.T) {
	r := NewRouter()
	r.SetModel(ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 2}, []Endpoint{{Pod: "a-1", Addr: "x:1", Ready: true}})
	var more atomic.Int32
	r.Demand = func(_ types.NamespacedName, first bool) {
		if !first {
			more.Add(1)
		}
	}
	t1, _ := r.Acquire(context.Background(), keyA)
	t2, _ := r.Acquire(context.Background(), keyA)
	if more.Load() == 0 || t2.Pod != "a-1" {
		t.Fatalf("more %d, second ticket %+v", more.Load(), t2)
	}
	t1.Done()
	t2.Done()
}

// Two models with the same name in different namespaces: the older one
// keeps the name, the newer one reports the conflict and serves its other
// names. When the older one goes, the newer one takes the name.
func TestRouterNameConflicts(t *testing.T) {
	r := NewRouter()
	old := types.NamespacedName{Namespace: "team-a", Name: "llm"}
	young := types.NamespacedName{Namespace: "team-b", Name: "llm"}
	t0 := time.Now()
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	r.SetModel(ModelConfig{Key: old, Created: t0.Add(-time.Hour), Names: []string{"llm"}}, nil)
	if k, _ := r.Lookup("llm"); k != old {
		t.Fatalf("llm goes to %v, want the older model", k)
	}
	if k, _ := r.Lookup("llm-b"); k != young {
		t.Fatalf("llm-b goes to %v", k)
	}
	if c := r.Conflicts(young); len(c) != 1 || c[0] != "llm" {
		t.Fatalf("conflicts of the younger model: %v", c)
	}
	// A later update of the younger model does not take the name back.
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	if k, _ := r.Lookup("llm"); k != old {
		t.Fatalf("llm moved to %v", k)
	}
	r.RemoveModel(old)
	r.SetModel(ModelConfig{Key: young, Created: t0, Names: []string{"llm", "llm-b"}}, nil)
	if k, _ := r.Lookup("llm"); k != young || len(r.Conflicts(young)) != 0 {
		t.Fatalf("after the older model is gone: llm goes to %v, conflicts %v", k, r.Conflicts(young))
	}
}

func TestProxyLimitsTheBodiesInFlight(t *testing.T) {
	p := &Proxy{Router: NewRouter(), Log: quiet(), MaxBody: 100, MaxBodyInFlight: 150}
	if !p.reserve(100) {
		t.Fatal("first body refused")
	}
	if p.reserve(100) {
		t.Fatal("second body accepted beyond the budget")
	}
	p.release(100)
	if !p.reserve(145) {
		t.Fatal("body refused after the release")
	}
	srv := httptest.NewServer(p)
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("status %d with the budget taken", resp.StatusCode)
	}
}

func TestProxyRefusesUncleanPaths(t *testing.T) {
	srv := httptest.NewServer(&Proxy{Router: NewRouter(), Log: quiet()})
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/x/../../admin", strings.NewReader(`{"model":"m"}`))
	req.URL.Opaque = "/v1/x/../../admin"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
