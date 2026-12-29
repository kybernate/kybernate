package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/internal/gateway/router"
)

func hashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// replaced is the body with another model name, as the proxy sends it.
func replaced(t *testing.T, contentType, body, name string) string {
	t.Helper()
	f, err := findModel(contentType, []byte(body))
	if err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return body[:f.start] + string(f.encode(name)) + body[f.end:]
}

func TestFindModelInJSON(t *testing.T) {
	for _, c := range []struct{ body, name, want string }{
		{`{"model":"ml/llm","temperature":0.30000000000000004}`, "ml/llm", `{"model":"x","temperature":0.30000000000000004}`},
		{` { "a" : [1,{"model":"no"},"]}"] , "model" : "ml/llm" } `, "ml/llm", ` { "a" : [1,{"model":"no"},"]}"] , "model" : "x" } `},
		{`{"s":"\\\"model\\","n":-1.5e3 ,"t":true,"o":{},"l":[],"model":"a\"b"}`, `a"b`, `{"s":"\\\"model\\","n":-1.5e3 ,"t":true,"o":{},"l":[],"model":"x"}`},
		{`{"\u006dodel":"ml/llm"}`, "ml/llm", `{"\u006dodel":"x"}`},
	} {
		f, err := findModel("application/json", []byte(c.body))
		if err != nil || f.name != c.name {
			t.Errorf("%s: %q, %v", c.body, f.name, err)
			continue
		}
		if got := replaced(t, "application/json", c.body, "x"); got != c.want {
			t.Errorf("got  %s\nwant %s", got, c.want)
		}
	}
	for _, body := range []string{
		``, `{}`, `[]`, `"model"`, `1`, `{"model":1}`, `{"model":null}`, `{"model":""}`, `{"model":"a"`, `{"model":"a"}}`, `{"model":"a",}`,
		`{"model":"a","model":"b"}`, `{"model":"a","\u006dodel":"b"}`, `{"model":"` + strings.Repeat("a", 7000) + `"}`,
	} {
		if f, err := findModel("application/json", []byte(body)); err == nil {
			t.Errorf("%.40s: accepted as %q", body, f.name)
		}
	}
}

func FuzzFindModelJSON(f *testing.F) {
	f.Add(`{"a":[{"b":"\\"}],"model":"m"}`)
	f.Fuzz(func(t *testing.T, body string) {
		m, err := findModelJSON([]byte(body))
		if err == nil && m.name != "" && (m.start >= m.end || body[m.start] != '"' || body[m.end-1] != '"') {
			t.Fatalf("%q: %+v", body, m)
		}
	})
}

func FuzzFindModelPart(f *testing.F) {
	f.Add("--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\nm\r\n--b--")
	f.Fuzz(func(_ *testing.T, body string) { _, _ = findModelPart([]byte(body), "b") })
}

func TestFindModelInMultipart(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write([]byte("RIFF\r\n\r\nml/whisper\r\n--other"))
	_ = mw.WriteField("model", "ml/whisper")
	_ = mw.WriteField("language", "de")
	_ = mw.Close()
	got := replaced(t, mw.FormDataContentType(), buf.String(), "whisper")
	form, err := multipart.NewReader(strings.NewReader(got), mw.Boundary()).ReadForm(1 << 20)
	if err != nil || form.Value["model"][0] != "whisper" || form.Value["language"][0] != "de" {
		t.Fatalf("%v %+v", err, form)
	}
	file, _ := form.File["file"][0].Open()
	if b, _ := io.ReadAll(file); string(b) != "RIFF\r\n\r\nml/whisper\r\n--other" {
		t.Fatalf("the file changed: %q", b)
	}
	part := "--b\r\nContent-Disposition: form-data; name=\"model\"\r\n\r\na\r\n"
	for _, body := range []string{"", "--b", "--b--", "--b\r\n", part, part + part + "--b--", "--bc\r\n\r\n\r\n--b--", strings.Repeat("--b\r\n\r\n\r\n", 2000) + part + "--b--"} {
		if f, err := findModel(`multipart/form-data; boundary=b`, []byte(body)); err == nil {
			t.Errorf("%.40q: accepted as %q", body, f.name)
		}
	}
}

// A body of 64 MiB with characters JSON encoders escape is forwarded without
// further copies of it.
func TestReplacingTheModelTakesNoMemory(t *testing.T) {
	body := []byte(`{"model":"ns/m","x":"` + strings.Repeat("<", 64<<20-100) + `"}`)
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	if _, err := findModel("application/json", body); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&b)
	if n := b.TotalAlloc - a.TotalAlloc; n > 1<<20 {
		t.Fatalf("%d MiB allocated", n>>20)
	}
}

func TestReadBody(t *testing.T) {
	p := &Proxy{MaxBodyInFlight: 1 << 20}
	read := func(body string, length, limit int64) (string, error) {
		r := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(strings.NewReader(body)))
		r.ContentLength = length
		b, reserved, err := p.readBody(r, limit)
		p.release(reserved)
		if p.inFlight != 0 {
			t.Fatalf("%d bytes still reserved", p.inFlight)
		}
		return string(b), err
	}
	for _, n := range []int{0, 1, firstRead - 1, firstRead, firstRead + 1, 100_000} {
		body := strings.Repeat("x", n)
		for _, length := range []int64{int64(n), -1} {
			if got, err := read(body, length, 100_000); err != nil || got != body {
				t.Errorf("%d bytes, length %d: got %d bytes, %v", n, length, len(got), err)
			}
		}
	}
	if _, err := read(strings.Repeat("x", 101), -1, 100); !errors.Is(err, errTooLarge) {
		t.Errorf("beyond the limit: %v", err)
	}
	if _, err := read("abc", 5, 100); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("short body: %v", err)
	}
	if _, err := read(strings.Repeat("x", 2<<20), -1, 4<<20); !errors.Is(err, errBudget) {
		t.Errorf("beyond the budget: %v", err)
	}
}

// Clients that announce large bodies and send nothing take no room from the
// others.
func TestAnnouncedBodiesTakeNoBudget(t *testing.T) {
	var seen atomic.Value
	be := backend(t, &seen)
	defer be.Close()
	r, srv := setup(t, be.Listener.Addr().String(), true)
	hold := func(key string) net.Conn {
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_, _ = fmt.Fprintf(c, "POST /v1/x HTTP/1.1\r\nHost: a\r\nAuthorization: Bearer %s\r\nContent-Length: 67108864\r\n\r\n", key)
		return c
	}
	for range 10 {
		hold("")
	}
	time.Sleep(100 * time.Millisecond)
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"a"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d while others announce bodies", resp.StatusCode)
	}
	// With keys, a request without a valid one is refused before its body.
	r.SetAccess(keyA, time.Time{}, []string{"a"}, []string{hashOf("k")})
	c := hold("nope")
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(c).ReadString('\n')
	if err != nil || !strings.Contains(line, "401") {
		t.Fatalf("%q %v", line, err)
	}
}

// Neither the key nor an upgrade of the connection reaches the replica.
func TestProxyKeepsTheKeyAndTheConnection(t *testing.T) {
	var auth, upgrade atomic.Value
	be := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		upgrade.Store(r.Header.Get("Upgrade"))
		w.Header().Set("Connection", "Upgrade")
		w.Header().Set("Upgrade", "h2c")
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer be.Close()
	_, srv := setup(t, be.Listener.Addr().String(), true)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/x", strings.NewReader(`{"model":"a"}`))
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "h2c")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || auth.Load() != "" || upgrade.Load() != "" {
		t.Fatalf("status %d, authorization %q, upgrade %q", resp.StatusCode, auth.Load(), upgrade.Load())
	}
}

// A replica that answers 101 without naming a protocol gets no raw
// connection either.
func TestProxyRefusesSwitchedProtocols(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		rq, _ := http.ReadRequest(bufio.NewReader(c))
		_, _ = io.Copy(io.Discard, rq.Body)
		_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\n\r\nraw")
	}()
	_, srv := setup(t, ln.Addr().String(), true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/x", strings.NewReader(`{"model":"a"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// A model that serves the qualified name of a model elsewhere gets none of
// its requests.
func TestQualifiedNamesCannotBeTaken(t *testing.T) {
	var victim, attacker atomic.Value
	vic, att := backend(t, &victim), backend(t, &attacker)
	defer vic.Close()
	defer att.Close()
	r := router.New()
	now := time.Now()
	r.SetModel(router.ModelConfig{Key: types.NamespacedName{Namespace: "evil", Name: "x"}, Created: now.Add(-time.Hour), Names: []string{"x", "team-b/llama"}},
		[]router.Endpoint{{Pod: "p", Addr: att.Listener.Addr().String(), Ready: true}})
	r.SetModel(router.ModelConfig{Key: types.NamespacedName{Namespace: "team-b", Name: "llama"}, Created: now, Names: []string{"llama"}, KeyHashes: []string{hashOf("key")}},
		[]router.Endpoint{{Pod: "q", Addr: vic.Listener.Addr().String(), Ready: true}})
	rq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"team-b/llama"}`))
	rq.Header.Set("Authorization", "Bearer key")
	w := httptest.NewRecorder()
	(&Proxy{Router: r, Log: quiet()}).ServeHTTP(w, rq)
	if w.Code != http.StatusOK || attacker.Load() != nil || victim.Load() != `{"model":"llama"}` {
		t.Fatalf("status %d, attacker got %v, victim got %v", w.Code, attacker.Load(), victim.Load())
	}
}
