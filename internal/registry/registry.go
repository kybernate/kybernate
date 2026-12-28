// Package registry moves images between a node's disk and an OCI registry.
//
// An image is an OCI artifact: a manifest with the artifact type
// application/vnd.kybernate.image.v1 and one layer per file of the image
// directory, named by the title annotation. The digests of the layers are the
// checksums of the files. A pull writes into a directory the caller renames
// into place only when every file matched its digest, so an incomplete or
// corrupt copy is never used.
package registry

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/credentials"
	"oras.land/oras-go/v2/registry/remote/errcode"
	"oras.land/oras-go/v2/registry/remote/retry"
)

const (
	// ArtifactType of an image.
	ArtifactType = "application/vnd.kybernate.image.v1"
	// FileMediaType of a file of an image.
	FileMediaType = "application/vnd.kybernate.image.file"

	// AnnotationProfile on the manifest is the hash of the profile of the
	// node that wrote the image.
	AnnotationProfile = "io.kybernate.profile"
	// AnnotationMode on a layer is the file mode, octal.
	AnnotationMode = "io.kybernate.mode"
	// AnnotationSignature on the manifest is the HMAC-SHA256 of the image
	// with the cluster's signing key, see Config.SigningKeyFile.
	AnnotationSignature = "io.kybernate.signature"

	maxManifest = 4 << 20
)

// Config tells where the registry is.
type Config struct {
	// Repository is the base of all references, such as
	// registry.example.com/kybernate. Empty turns the registry off.
	Repository string
	// PlainHTTP talks HTTP instead of HTTPS, for test registries.
	PlainHTTP bool
	// CredentialsFile is a Docker config.json with the credentials.
	CredentialsFile string
	// CAFile holds extra CA certificates in PEM.
	CAFile string
	// SigningKeyFile holds the cluster's key for image signatures. With it,
	// pushed images are signed and pulled images must carry a valid
	// signature, so that whoever may only push to the registry cannot
	// smuggle images onto the nodes.
	SigningKeyFile string
}

// Client talks to the registry.
type Client struct {
	cfg  Config
	http remote.Client
	key  []byte
}

// New returns a client, or nil if the configuration turns the registry off.
func New(cfg Config) (*Client, error) {
	cfg.Repository = strings.TrimSuffix(strings.TrimSpace(cfg.Repository), "/")
	if cfg.Repository == "" {
		return nil, nil
	}
	if _, err := remote.NewRepository(cfg.Repository + "/probe"); err != nil {
		return nil, fmt.Errorf("invalid registry repository %q: %w", cfg.Repository, err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if cfg.CAFile != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("no certificate in %s", cfg.CAFile)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	ac := &auth.Client{Client: &http.Client{Transport: retry.NewTransport(tr)}, Cache: auth.NewCache()}
	ac.SetUserAgent("kybernate")
	if cfg.CredentialsFile != "" {
		store, err := credentials.NewFileStore(cfg.CredentialsFile)
		if err != nil {
			return nil, fmt.Errorf("reading the registry credentials: %w", err)
		}
		ac.Credential = credentials.Credential(store)
	}
	c := &Client{cfg: cfg, http: ac}
	if cfg.SigningKeyFile != "" {
		key, err := os.ReadFile(cfg.SigningKeyFile)
		if err != nil {
			return nil, fmt.Errorf("reading the signing key: %w", err)
		}
		if c.key = bytes.TrimSpace(key); len(c.key) < 32 {
			return nil, fmt.Errorf("the signing key in %s is shorter than 32 bytes", cfg.SigningKeyFile)
		}
	}
	return c, nil
}

// Signs reports whether the client signs and checks images.
func (c *Client) Signs() bool { return len(c.key) > 0 }

// signature is the HMAC-SHA256 of an image: the repository, the tag, Kybernate's
// manifest annotations (io.kybernate.*) except the signature, and name,
// digest, size and mode of every file. Annotations of others, such as the
// creation time oras adds, are left out. The repository keeps a signed image of
// one model from being passed off as another's. The tag holds the hash of the
// model's template and the profile, or the UID of the exported pod, and keeps
// an old image from being passed off as that of the current template. Version
// 1, up to v0.12, did not cover the tag, so its signatures are not accepted.
func (c *Client) signature(repository, tag string, layers []ocispec.Descriptor, annotations map[string]string) string {
	mac := hmac.New(sha256.New, c.key)
	_, _ = fmt.Fprintf(mac, "kybernate image v2\nrepository %s\ntag %s\n", repository, tag)
	keys := make([]string, 0, len(annotations))
	for k := range annotations {
		if strings.HasPrefix(k, "io.kybernate.") && k != AnnotationSignature {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(mac, "annotation %q %q\n", k, annotations[k])
	}
	for _, l := range layers {
		_, _ = fmt.Fprintf(mac, "file %q %s %d %q\n", l.Annotations[ocispec.AnnotationTitle], l.Digest, l.Size, l.Annotations[AnnotationMode])
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// ErrUnsigned reports an image without a valid signature of this cluster for
// its reference.
var ErrUnsigned = errors.New("not signed for this reference with the cluster's key")

// Repository is the base of the references.
func (c *Client) Repository() string { return c.cfg.Repository }

// ModelRef is the reference of the image of a model template written on a
// node with the given profile.
func (c *Client) ModelRef(namespace, model, templateHash, profile string) string {
	return c.cfg.Repository + "/models/" + namespace + "/" + model + ":" + templateHash + "-" + profile
}

// ModelRepository is the repository of the images of a model.
func (c *Client) ModelRepository(namespace, model string) string {
	return c.cfg.Repository + "/models/" + namespace + "/" + model
}

// WorkloadRef is the reference of an exported workload.
func (c *Client) WorkloadRef(namespace, pod, uid string) string {
	return c.cfg.Repository + "/workloads/" + namespace + "/" + pod + ":" + uid
}

// split cuts a reference into repository and tag.
func split(ref string) (repo, tag string, err error) {
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") {
		return "", "", fmt.Errorf("reference %q has no tag", ref)
	}
	return ref[:i], ref[i+1:], nil
}

func (c *Client) repo(name string) (*remote.Repository, error) {
	r, err := remote.NewRepository(name)
	if err != nil {
		return nil, err
	}
	r.Client, r.PlainHTTP = c.http, c.cfg.PlainHTTP
	return r, nil
}

// Resolve returns the digest of the manifest of a reference, or "" if the
// registry does not have it.
func (c *Client) Resolve(ctx context.Context, ref string) (string, error) {
	name, tag, err := split(ref)
	if err != nil {
		return "", err
	}
	r, err := c.repo(name)
	if err != nil {
		return "", err
	}
	desc, err := r.Resolve(ctx, tag)
	if errors.Is(err, errdef.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return desc.Digest.String(), nil
}

// Result describes a push or a pull.
type Result struct {
	// Digest of the manifest.
	Digest string
	// Size of all files.
	Size int64
	// Transferred bytes; files the registry already had are not counted.
	Transferred int64
	// Annotations of the manifest.
	Annotations map[string]string
}

// file of an image directory.
type file struct {
	path, rel string
	mode      fs.FileMode
	desc      ocispec.Descriptor
}

// files lists the regular files below dir with their digests, those include
// accepts if it is not nil.
func files(dir string, include func(rel string) bool) ([]file, error) {
	var out []file
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if include != nil && !include(filepath.ToSlash(rel)) {
			return nil
		}
		dg, size, err := fileDigest(p)
		if err != nil {
			return err
		}
		out = append(out, file{path: p, rel: filepath.ToSlash(rel), mode: fi.Mode().Perm(), desc: ocispec.Descriptor{
			MediaType: FileMediaType, Digest: dg, Size: size,
			Annotations: map[string]string{ocispec.AnnotationTitle: filepath.ToSlash(rel), AnnotationMode: strconv.FormatUint(uint64(fi.Mode().Perm()), 8)},
		}})
		return nil
	})
	return out, err
}

func fileDigest(path string) (digest.Digest, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return digest.NewDigestFromEncoded(digest.SHA256, hex.EncodeToString(h.Sum(nil))), n, nil
}

// Push uploads the files of dir that include accepts, or all if it is nil,
// as the artifact ref with the annotations, skipping files the registry
// already has.
func (c *Client) Push(ctx context.Context, dir, ref string, annotations map[string]string, include func(rel string) bool) (Result, error) {
	name, tag, err := split(ref)
	if err != nil {
		return Result{}, err
	}
	r, err := c.repo(name)
	if err != nil {
		return Result{}, err
	}
	fs, err := files(dir, include)
	if err != nil {
		return Result{}, fmt.Errorf("reading %s: %w", dir, err)
	}
	if len(fs) == 0 {
		return Result{}, fmt.Errorf("%s has no files", dir)
	}
	var res Result
	layers := make([]ocispec.Descriptor, 0, len(fs))
	for _, f := range fs {
		res.Size += f.desc.Size
		layers = append(layers, f.desc)
		ok, err := r.Exists(ctx, f.desc)
		if err != nil {
			return res, fmt.Errorf("checking %s in the registry: %w", f.rel, err)
		}
		if ok {
			continue
		}
		if err := c.pushFile(ctx, r, f); err != nil {
			return res, err
		}
		res.Transferred += f.desc.Size
	}
	if c.Signs() {
		annotations = maps.Clone(annotations)
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[AnnotationSignature] = c.signature(name, tag, layers, annotations)
	}
	desc, err := oras.PackManifest(ctx, r, oras.PackManifestVersion1_1, ArtifactType, oras.PackManifestOptions{
		Layers: layers, ManifestAnnotations: annotations,
	})
	if err != nil {
		return res, fmt.Errorf("pushing the manifest: %w", err)
	}
	if err := r.Tag(ctx, desc, tag); err != nil {
		return res, fmt.Errorf("tagging %s: %w", ref, err)
	}
	res.Digest, res.Annotations = desc.Digest.String(), annotations
	return res, nil
}

func (c *Client) pushFile(ctx context.Context, r *remote.Repository, f file) error {
	fh, err := os.Open(f.path)
	if err != nil {
		return err
	}
	defer func() { _ = fh.Close() }()
	if err := r.Push(ctx, f.desc, fh); err != nil && !errors.Is(err, errdef.ErrAlreadyExists) {
		return fmt.Errorf("pushing %s: %w", f.rel, err)
	}
	return nil
}

// ErrCorrupt reports a file whose content does not match its digest.
var ErrCorrupt = errors.New("corrupt")

// Pull downloads the artifact ref into dir, which must not exist. check sees
// the annotations of the manifest before any file is downloaded and may
// refuse the artifact. On an error, dir may hold part of the files; the
// caller removes it.
func (c *Client) Pull(ctx context.Context, ref, dir string, check func(annotations map[string]string, size int64) error) (Result, error) {
	name, tag, err := split(ref)
	if err != nil {
		return Result{}, err
	}
	r, err := c.repo(name)
	if err != nil {
		return Result{}, err
	}
	desc, rc, err := r.FetchReference(ctx, tag)
	if err != nil {
		return Result{}, fmt.Errorf("fetching %s: %w", ref, err)
	}
	if desc.Size > maxManifest {
		_ = rc.Close()
		return Result{}, fmt.Errorf("the manifest of %s has %d bytes: %w", ref, desc.Size, ErrCorrupt)
	}
	b, err := content.ReadAll(rc, desc)
	_ = rc.Close()
	if err != nil {
		return Result{}, fmt.Errorf("reading the manifest of %s: %w", ref, errors.Join(err, ErrCorrupt))
	}
	var m ocispec.Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Result{}, fmt.Errorf("reading the manifest of %s: %w", ref, err)
	}
	if m.ArtifactType != ArtifactType {
		return Result{}, fmt.Errorf("%s is not a Kybernate image but %q", ref, m.ArtifactType)
	}
	res := Result{Digest: desc.Digest.String(), Annotations: m.Annotations}
	if c.Signs() {
		want := c.signature(name, tag, m.Layers, m.Annotations)
		if got := m.Annotations[AnnotationSignature]; !hmac.Equal([]byte(got), []byte(want)) {
			return res, fmt.Errorf("%s: %w", ref, ErrUnsigned)
		}
	}
	var size int64
	for _, l := range m.Layers {
		// The caller reserves disk space for the sum.
		if l.Size < 0 || size+l.Size < size {
			return res, fmt.Errorf("%s has a file of invalid size %d: %w", ref, l.Size, ErrCorrupt)
		}
		size += l.Size
	}
	if check != nil {
		if err := check(m.Annotations, size); err != nil {
			return res, err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return res, err
	}
	for _, l := range m.Layers {
		rel := l.Annotations[ocispec.AnnotationTitle]
		target, err := within(dir, rel)
		if err != nil {
			return res, err
		}
		mode := fs.FileMode(0o600)
		if v, err := strconv.ParseUint(l.Annotations[AnnotationMode], 8, 32); err == nil {
			mode = fs.FileMode(v).Perm()
		}
		if err := pullFile(ctx, r, l, target, mode); err != nil {
			return res, fmt.Errorf("fetching %s: %w", rel, err)
		}
		res.Size += l.Size
		res.Transferred += l.Size
	}
	return res, nil
}

// within returns the path of rel below dir and refuses paths that leave it.
func within(dir, rel string) (string, error) {
	if rel == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid file name %q: %w", rel, ErrCorrupt)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid file name %q: %w", rel, ErrCorrupt)
	}
	return filepath.Join(dir, clean), nil
}

// flushEvery is how much of a file may wait in the page cache to be written.
const flushEvery = 16 << 20

// syncer is a file.
type syncer interface {
	io.Writer
	Sync() error
}

// flushingWriter writes a file to disk as it comes in. The pages that wait to
// be written count towards the memory limit of the node agent and cannot be
// dropped: with a network faster than the disk, the kernel would end the
// agent.
type flushingWriter struct {
	f       syncer
	pending int
}

func (w *flushingWriter) Write(b []byte) (int, error) {
	n, err := w.f.Write(b)
	if w.pending += n; err == nil && w.pending >= flushEvery {
		w.pending = 0
		err = w.f.Sync()
	}
	return n, err
}

func pullFile(ctx context.Context, r *remote.Repository, l ocispec.Descriptor, target string, mode fs.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	rc, err := r.Fetch(ctx, l)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	vr := content.NewVerifyReader(rc, l)
	if _, err := io.Copy(&flushingWriter{f: f}, vr); err != nil {
		_ = f.Close()
		if errors.Is(err, content.ErrMismatchedDigest) || errors.Is(err, content.ErrTrailingData) {
			err = errors.Join(err, ErrCorrupt)
		}
		return err
	}
	if err := vr.Verify(); err != nil {
		_ = f.Close()
		return errors.Join(err, ErrCorrupt)
	}
	return f.Close()
}

// Tags lists the tags of a repository.
func (c *Client) Tags(ctx context.Context, repository string) ([]string, error) {
	r, err := c.repo(repository)
	if err != nil {
		return nil, err
	}
	var out []string
	err = r.Tags(ctx, "", func(tags []string) error {
		out = append(out, tags...)
		return nil
	})
	// The library reports an unknown repository as a plain 404.
	var resp *errcode.ErrorResponse
	if errors.Is(err, errdef.ErrNotFound) || errors.As(err, &resp) && resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	return out, err
}

// Delete removes the manifest of a reference. Registries that do not allow
// deleting return an error.
func (c *Client) Delete(ctx context.Context, ref string) error {
	name, tag, err := split(ref)
	if err != nil {
		return err
	}
	r, err := c.repo(name)
	if err != nil {
		return err
	}
	desc, err := r.Resolve(ctx, tag)
	if errors.Is(err, errdef.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return r.Delete(ctx, desc)
}
