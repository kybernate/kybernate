package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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

	"github.com/kybernate/kybernate/internal/gateway/router"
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

func setup(t *testing.T, addr string, ready bool) (*router.Router, *httptest.Server) {
	r := router.New()
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a", "alias"}, PerReplica: 4, MaxReplicas: 1, MaxQueue: 2, QueueTimeout: time.Second, HasImage: true},
		[]router.Endpoint{{Pod: "a-1", Addr: addr, Ready: ready}})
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
func TestProxyLimitsTheBodiesInFlight(t *testing.T) {
	p := &Proxy{Router: router.New(), Log: quiet(), MaxBody: 100, MaxBodyInFlight: 150}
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
	srv := httptest.NewServer(&Proxy{Router: router.New(), Log: quiet()})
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

func TestWithModel(t *testing.T) {
	got, err := withModel("application/json", []byte(`{"model":"ml/llm","messages":[{"role":"user","content":"hi"}],"temperature":0.30000000000000004}`), "llm")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), `"model":"llm"`) || !strings.Contains(string(got), `0.30000000000000004`) {
		t.Fatalf("json: %s", got)
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", "ml/whisper")
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write([]byte("RIFF....WAVE"))
	_ = mw.Close()
	got, err = withModel(mw.FormDataContentType(), buf.Bytes(), "whisper")
	if err != nil {
		t.Fatal(err)
	}
	name, err := modelOf(mw.FormDataContentType(), got)
	if err != nil || name != "whisper" || !bytes.Contains(got, []byte("RIFF....WAVE")) {
		t.Fatalf("multipart: %q %v", name, err)
	}
}

func TestProxyChecksAPIKeysAndStripsTheNamespace(t *testing.T) {
	var seen atomic.Value
	srv := backend(t, &seen)
	r := router.New()
	sum := sha256.Sum256([]byte("k1"))
	r.SetModel(router.ModelConfig{Key: keyA, Names: []string{"a"}, PerReplica: 1, MaxReplicas: 1, KeyHashes: []string{hex.EncodeToString(sum[:])}},
		[]router.Endpoint{{Pod: "a-1", Addr: srv.Listener.Addr().String(), Ready: true}})
	p := &Proxy{Router: r, Log: quiet()}
	gw := httptest.NewServer(p)
	t.Cleanup(gw.Close)

	post := func(model, key string) *http.Response {
		req, _ := http.NewRequest(http.MethodPost, gw.URL+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`"}`))
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp
	}
	if resp := post("ml/a", ""); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without a key: %d", resp.StatusCode)
	}
	if resp := post("ml/a", "nope"); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("with a wrong key: %d", resp.StatusCode)
	}
	if resp := post("ml/a", "k1"); resp.StatusCode != http.StatusOK {
		t.Fatalf("with the key: %d", resp.StatusCode)
	}
	if body, _ := seen.Load().(string); !strings.Contains(body, `"model":"a"`) {
		t.Fatalf("the server got %s", body)
	}
}
