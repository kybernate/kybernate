// Package registrytest is an in-memory OCI registry for tests: blobs with
// monolithic uploads, manifests by tag and digest, tag lists and deletes.
package registrytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Registry is the test registry.
type Registry struct {
	*httptest.Server
	mu        sync.Mutex
	blobs     map[string][]byte
	manifests map[string]map[string]manifest // repository -> tag or digest -> manifest
	uploads   int
	// Pushed counts blob uploads.
	Pushed int
}

type manifest struct {
	mediaType string
	body      []byte
}

var (
	blobPath     = regexp.MustCompile(`^/v2/(.+)/blobs/(sha256:[0-9a-f]{64})$`)
	uploadPath   = regexp.MustCompile(`^/v2/(.+)/blobs/uploads/(\d*)$`)
	manifestPath = regexp.MustCompile(`^/v2/(.+)/manifests/([^/]+)$`)
	tagsPath     = regexp.MustCompile(`^/v2/(.+)/tags/list$`)
)

// New starts a registry.
func New() *Registry {
	r := &Registry{blobs: map[string][]byte{}, manifests: map[string]map[string]manifest{}}
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	return r
}

// Host is the host:port of the registry.
func (r *Registry) Host() string { return strings.TrimPrefix(r.URL, "http://") }

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// Corrupt flips a byte of every blob of the given size, as a damaged copy
// in the registry would.
func (r *Registry) Corrupt(size int) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for d, b := range r.blobs {
		if len(b) == size && size > 0 {
			c := append([]byte(nil), b...)
			c[0] ^= 0xff
			r.blobs[d] = c
			n++
		}
	}
	return n
}

// Tags returns the tags of a repository.
func (r *Registry) Tags(repo string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for t := range r.manifests[repo] {
		if !strings.HasPrefix(t, "sha256:") {
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func (r *Registry) serve(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := req.URL.Path
	switch {
	case p == "/v2/" || p == "/v2":
		w.WriteHeader(http.StatusOK)
	case blobPath.MatchString(p):
		d := blobPath.FindStringSubmatch(p)[2]
		b, ok := r.blobs[d]
		if !ok {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		w.Header().Set("Docker-Content-Digest", d)
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_, _ = w.Write(b)
		}
	case uploadPath.MatchString(p):
		m := uploadPath.FindStringSubmatch(p)
		switch req.Method {
		case http.MethodPost:
			r.uploads++
			w.Header().Set("Location", "/v2/"+m[1]+"/blobs/uploads/"+strconv.Itoa(r.uploads))
			w.WriteHeader(http.StatusAccepted)
		case http.MethodPut:
			b, _ := io.ReadAll(req.Body)
			d := req.URL.Query().Get("digest")
			if digestOf(b) != d {
				http.Error(w, `{"errors":[{"code":"DIGEST_INVALID"}]}`, http.StatusBadRequest)
				return
			}
			r.blobs[d] = b
			r.Pushed++
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	case manifestPath.MatchString(p):
		m := manifestPath.FindStringSubmatch(p)
		repo, ref := m[1], m[2]
		switch req.Method {
		case http.MethodPut:
			b, _ := io.ReadAll(req.Body)
			var probe struct {
				MediaType string `json:"mediaType"`
			}
			_ = json.Unmarshal(b, &probe)
			mt := req.Header.Get("Content-Type")
			if mt == "" {
				mt = probe.MediaType
			}
			if r.manifests[repo] == nil {
				r.manifests[repo] = map[string]manifest{}
			}
			d := digestOf(b)
			r.manifests[repo][ref] = manifest{mt, b}
			r.manifests[repo][d] = manifest{mt, b}
			w.Header().Set("Docker-Content-Digest", d)
			w.WriteHeader(http.StatusCreated)
		case http.MethodGet, http.MethodHead:
			mf, ok := r.manifests[repo][ref]
			if !ok {
				http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", mf.mediaType)
			w.Header().Set("Content-Length", strconv.Itoa(len(mf.body)))
			w.Header().Set("Docker-Content-Digest", digestOf(mf.body))
			w.WriteHeader(http.StatusOK)
			if req.Method == http.MethodGet {
				_, _ = w.Write(mf.body)
			}
		case http.MethodDelete:
			mf, ok := r.manifests[repo][ref]
			if !ok {
				http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
				return
			}
			d := digestOf(mf.body)
			for k, v := range r.manifests[repo] {
				if digestOf(v.body) == d {
					delete(r.manifests[repo], k)
				}
			}
			w.WriteHeader(http.StatusAccepted)
		}
	case tagsPath.MatchString(p):
		repo := tagsPath.FindStringSubmatch(p)[1]
		if _, ok := r.manifests[repo]; !ok {
			http.Error(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		var tags []string
		for t := range r.manifests[repo] {
			if !strings.HasPrefix(t, "sha256:") {
				tags = append(tags, t)
			}
		}
		sort.Strings(tags)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
	default:
		http.NotFound(w, req)
	}
}
