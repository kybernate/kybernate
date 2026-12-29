package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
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
	// while it reads them and while they wait for a replica. Only what was
	// read counts, not what a client announces. A request beyond it gets 429.
	// 192 MiB by default.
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
	// The body names the model, but a key that no model takes is refused
	// before anything of the body is held.
	if !p.Router.MayRequest(bearer(r)) {
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusUnauthorized, "invalid_api_key", "the API key is missing or not valid for any model")
		return
	}
	timeout := p.BodyTimeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(timeout))
	body, reserved, err := p.readBody(r, limit)
	defer func() { p.release(reserved) }()
	_ = rc.SetReadDeadline(time.Time{})
	if err != nil {
		// The rest of the body is not read.
		w.Header().Set("Connection", "close")
		switch {
		case errors.Is(err, errBudget):
			writeError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "the gateway holds too many request bodies, try again")
		case errors.Is(err, errTooLarge):
			writeError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "request body too large")
		default:
			writeError(w, http.StatusBadRequest, "invalid_request_error", "the request body could not be read")
		}
		return
	}
	model, err := findModel(r.Header.Get("Content-Type"), body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	name := model.name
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
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols {
				return errors.New("the replica switched protocols")
			}
			return nil
		},
		FlushInterval: -1,
		Transport:     p.Transport,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			p.Log.Warn("forwarding failed", "model", name, "pod", t.Pod, "error", err)
			writeError(w, http.StatusBadGateway, "bad_gateway", "the replica did not answer")
		},
	}
	// The server knows the model by its name without the namespace. Only
	// the name is replaced; the rest of the body is forwarded as it came.
	if served != name {
		value := model.encode(served)
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(body[:model.start]), bytes.NewReader(value), bytes.NewReader(body[model.end:])))
		r.ContentLength = int64(len(body) - (model.end - model.start) + len(value))
	} else {
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
	}
	r.TransferEncoding = nil
	r.Header.Set("Content-Length", strconv.FormatInt(r.ContentLength, 10))
	// The key is for the gateway, not for the owner of the model. A
	// connection switched to another protocol would bypass the checks of
	// the gateway.
	r.Header.Del("Authorization")
	r.Header.Del("Upgrade")
	rp.ServeHTTP(rec, r)
	var ttfb time.Duration
	if !rec.first.IsZero() {
		ttfb = rec.first.Sub(start)
	}
	p.Metrics.ObserveRequest(name, rec.code, t.Queued, ttfb, t.Cold)
}

// bearer returns the token of the Authorization header.
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "Bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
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
