package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kybernate/kybernate/internal/gateway/metrics"
	"github.com/kybernate/kybernate/internal/gateway/router"
)

// Proxy serves the OpenAI-compatible API of all models. It reads the model
// from the request, waits for a replica and forwards the request to it,
// streaming the response.
type Proxy struct {
	Router *router.Router
	Log    *slog.Logger
	// MaxBody limits the size of a request body, 64 MiB by default.
	MaxBody int64
	// MaxBodyInFlight limits the request bodies the gateway holds at once,
	// while it reads them and while they wait for a replica. A request
	// beyond it gets 429. 192 MiB by default.
	MaxBodyInFlight int64
	// BodyTimeout limits how long reading a request body takes, 5 minutes by
	// default.
	BodyTimeout time.Duration

	mu       sync.Mutex
	inFlight int64
	// Metrics records requests; nil records nothing.
	Metrics *metrics.Metrics
	// Transport is used towards the replicas; nil uses a default one.
	Transport http.RoundTripper
}

// ServeHTTP implements http.Handler.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/healthz" || r.URL.Path == "/readyz":
		_, _ = w.Write([]byte("ok\n"))
	case r.Method == http.MethodGet && (r.URL.Path == "/v1/models" || r.URL.Path == "/models"):
		p.models(w)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/") && path.Clean(r.URL.Path) == r.URL.Path:
		p.forward(w, r)
	default:
		writeError(w, http.StatusNotFound, "not_found", "no route for "+r.Method+" "+r.URL.Path)
	}
}

func (p *Proxy) models(w http.ResponseWriter) {
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
	}
	resp := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: []model{}}
	for _, n := range p.Router.Names() {
		resp.Data = append(resp.Data, model{ID: n, Object: "model", OwnedBy: "kybernate"})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func (p *Proxy) forward(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	limit := p.MaxBody
	if limit <= 0 {
		limit = 64 << 20
	}
	if r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		return
	}
	// Hold room for the whole body before reading it: its length, or the
	// limit if the client does not tell it.
	reserved := limit
	if r.ContentLength >= 0 {
		reserved = r.ContentLength
	}
	if !p.reserve(reserved) {
		writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "the gateway holds too many request bodies, try again")
		return
	}
	defer p.release(reserved)
	timeout := p.BodyTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(timeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, min(limit, reserved)))
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large or unreadable")
		return
	}
	name, err := modelOf(r.Header.Get("Content-Type"), body)
	if err != nil || name == "" {
		writeError(w, http.StatusBadRequest, "invalid_request_error", "the request names no model")
		return
	}
	key, served, ok := p.Router.Lookup(name)
	if !ok {
		writeError(w, http.StatusNotFound, "model_not_found", fmt.Sprintf("the model %q does not exist", name))
		return
	}
	if !p.Router.Authorize(key, bearer(r)) {
		p.Metrics.ObserveRequest(name, http.StatusUnauthorized, time.Since(start), 0, false)
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "the API key is missing or not valid for this model")
		return
	}
	// The server knows the model by its name without the namespace.
	if served != name {
		if body, err = withModel(r.Header.Get("Content-Type"), body, served); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request_error", "the request could not be read")
			return
		}
	}
	t, err := p.Router.Acquire(r.Context(), key)
	if err != nil {
		code, kind := http.StatusServiceUnavailable, "service_unavailable"
		switch {
		case errors.Is(err, router.ErrQueueFull):
			code, kind = http.StatusTooManyRequests, "rate_limit_exceeded"
		case errors.Is(err, router.ErrUnknownModel):
			code, kind = http.StatusNotFound, "model_not_found"
		case errors.Is(err, context.Canceled):
			return
		}
		p.Metrics.ObserveRequest(name, code, time.Since(start), 0, false)
		writeError(w, code, kind, err.Error())
		return
	}
	defer t.Done()
	rec := &firstByte{ResponseWriter: w, code: http.StatusOK}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(&url.URL{Scheme: "http", Host: t.Addr})
			pr.Out.Host = t.Addr
			pr.SetXForwarded()
		},
		FlushInterval: -1,
		Transport:     p.Transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.Log.Warn("forwarding failed", "model", name, "pod", t.Pod, "error", err)
			writeError(w, http.StatusBadGateway, "bad_gateway", "the replica did not answer")
		},
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	rp.ServeHTTP(rec, r)
	var ttfb time.Duration
	if !rec.first.IsZero() {
		ttfb = rec.first.Sub(start)
	}
	p.Metrics.ObserveRequest(name, rec.code, t.Queued, ttfb, t.Cold)
}

// modelOf reads the field model of a JSON or multipart request.
func modelOf(contentType string, body []byte) (string, error) {
	mt, params, _ := mime.ParseMediaType(contentType)
	if strings.HasPrefix(mt, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			part, err := mr.NextPart()
			if err != nil {
				return "", err
			}
			if part.FormName() == "model" {
				b, err := io.ReadAll(io.LimitReader(part, 1024))
				return strings.TrimSpace(string(b)), err
			}
		}
	}
	var req struct {
		Model string `json:"model"`
	}
	err := json.Unmarshal(body, &req)
	return req.Model, err
}

// bearer returns the token of the Authorization header.
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// withModel replaces the field model of a JSON or multipart request.
// Multipart bodies keep their boundary, so the Content-Type stays valid.
func withModel(contentType string, body []byte, model string) ([]byte, error) {
	mt, params, _ := mime.ParseMediaType(contentType)
	if !strings.HasPrefix(mt, "multipart/") {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return nil, err
		}
		name, _ := json.Marshal(model)
		fields["model"] = name
		return json.Marshal(fields)
	}
	var out bytes.Buffer
	mw := multipart.NewWriter(&out)
	if err := mw.SetBoundary(params["boundary"]); err != nil {
		return nil, err
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		pw, err := mw.CreatePart(part.Header)
		if err != nil {
			return nil, err
		}
		if part.FormName() == "model" {
			_, err = io.WriteString(pw, model)
		} else {
			_, err = io.Copy(pw, part)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := mw.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// firstByte records the status and the time of the first byte of the body.
type firstByte struct {
	http.ResponseWriter
	code  int
	first time.Time
	wrote bool
}

func (f *firstByte) WriteHeader(code int) {
	if !f.wrote {
		f.code, f.wrote = code, true
	}
	f.ResponseWriter.WriteHeader(code)
}

func (f *firstByte) Write(b []byte) (int, error) {
	if f.first.IsZero() && len(b) > 0 {
		f.first = time.Now()
	}
	f.wrote = true
	return f.ResponseWriter.Write(b)
}

func (f *firstByte) Flush() {
	if fl, ok := f.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (f *firstByte) Unwrap() http.ResponseWriter { return f.ResponseWriter }

func writeError(w http.ResponseWriter, code int, kind, msg string) {
	w.Header().Set("Content-Type", "application/json")
	if code == http.StatusTooManyRequests || code == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "10")
	}
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": msg, "type": kind, "code": code}})
}

// reserve takes n bytes of the budget for request bodies.
func (p *Proxy) reserve(n int64) bool {
	budget := p.MaxBodyInFlight
	if budget <= 0 {
		budget = 192 << 20
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inFlight+n > budget {
		return false
	}
	p.inFlight += n
	return true
}

func (p *Proxy) release(n int64) {
	p.mu.Lock()
	p.inFlight -= n
	p.mu.Unlock()
}
