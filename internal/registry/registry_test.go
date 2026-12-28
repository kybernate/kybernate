package registry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry/remote"

	"github.com/kybernate/kybernate/internal/registry/registrytest"
)

func image(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "img")
	for name, content := range map[string]string{
		"pages-1.img":             strings.Repeat("p", 4096),
		"core-1.img":              "core",
		"kybernate-workload.json": `{"pod":"build"}`,
		"tmpfs/dev-42.tar.gz":     "tar",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func client(t *testing.T, reg *registrytest.Registry) *Client {
	t.Helper()
	c, err := New(Config{Repository: reg.Host() + "/kybernate/", PlainHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPushAndPull(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	c := client(t, reg)
	ctx := context.Background()
	ref := c.ModelRef("team", "llm", "1a2b3c4d5e", "abcdef012345")
	if ref != reg.Host()+"/kybernate/models/team/llm:1a2b3c4d5e-abcdef012345" {
		t.Fatalf("ref %s", ref)
	}
	if d, err := c.Resolve(ctx, ref); err != nil || d != "" {
		t.Fatalf("resolve before push: %q %v", d, err)
	}
	src := image(t)
	res, err := c.Push(ctx, src, ref, map[string]string{AnnotationProfile: "abcdef012345"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest == "" || res.Size != 4096+4+15+3 || res.Transferred != res.Size {
		t.Fatalf("push %+v", res)
	}
	if d, err := c.Resolve(ctx, ref); err != nil || d != res.Digest {
		t.Fatalf("resolve: %q %v", d, err)
	}
	// A second push of the same files uploads nothing.
	again, err := c.Push(ctx, src, c.ModelRef("team", "llm", "1a2b3c4d5e", "other"), nil, nil)
	if err != nil || again.Transferred != 0 {
		t.Fatalf("second push: %+v %v", again, err)
	}

	dst := filepath.Join(t.TempDir(), "copy")
	got, err := c.Pull(ctx, ref, dst, func(a map[string]string, _ int64) error {
		if a[AnnotationProfile] != "abcdef012345" {
			return errors.New("wrong profile")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Digest != res.Digest || got.Size != res.Size {
		t.Fatalf("pull %+v", got)
	}
	for _, name := range []string{"pages-1.img", "core-1.img", "kybernate-workload.json", "tmpfs/dev-42.tar.gz"} {
		a, _ := os.ReadFile(filepath.Join(src, name))
		b, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil || string(a) != string(b) {
			t.Fatalf("%s differs: %v", name, err)
		}
		if fi, _ := os.Stat(filepath.Join(dst, name)); fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v", name, fi.Mode())
		}
	}

	tags, err := c.Tags(ctx, c.ModelRepository("team", "llm"))
	if err != nil || len(tags) != 2 {
		t.Fatalf("tags %v %v", tags, err)
	}
	if err := c.Delete(ctx, c.ModelRef("team", "llm", "1a2b3c4d5e", "other")); err != nil {
		t.Fatal(err)
	}
	if tags := reg.Tags("kybernate/models/team/llm"); len(tags) != 1 || tags[0] != "1a2b3c4d5e-abcdef012345" {
		t.Fatalf("tags after delete %v", tags)
	}
	if err := c.Delete(ctx, c.ModelRef("team", "llm", "1a2b3c4d5e", "gone")); err != nil {
		t.Fatalf("deleting a missing tag: %v", err)
	}
}

func TestPullRefusesCorruptFiles(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	c := client(t, reg)
	ctx := context.Background()
	ref := c.WorkloadRef("team", "counter-0", "1234abcd")
	if _, err := c.Push(ctx, image(t), ref, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n := reg.Corrupt(4096); n != 1 {
		t.Fatalf("corrupted %d blobs", n)
	}
	_, err := c.Pull(ctx, ref, filepath.Join(t.TempDir(), "copy"), nil)
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("pulled a corrupt image: %v", err)
	}
}

func TestPullChecksBeforeDownloading(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	c := client(t, reg)
	ctx := context.Background()
	ref := c.WorkloadRef("team", "w", "1")
	if _, err := c.Push(ctx, image(t), ref, map[string]string{AnnotationProfile: "a"}, nil); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "copy")
	_, err := c.Pull(ctx, ref, dst, func(map[string]string, int64) error { return errors.New("other profile") })
	if err == nil || err.Error() != "other profile" {
		t.Fatalf("check: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("files were written although the check refused the image")
	}
}

func TestWithin(t *testing.T) {
	for _, bad := range []string{"", "/etc/passwd", "..", "../x", "a/../../x"} {
		if _, err := within("/img", bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if p, err := within("/img", "a/b.img"); err != nil || p != "/img/a/b.img" {
		t.Fatalf("%q %v", p, err)
	}
}

func TestOff(t *testing.T) {
	c, err := New(Config{})
	if c != nil || err != nil {
		t.Fatalf("empty config: %v %v", c, err)
	}
	if _, err := New(Config{Repository: "Not A Registry"}); err == nil {
		t.Fatal("invalid repository accepted")
	}
}

func signingClient(t *testing.T, reg *registrytest.Registry, key string) *Client {
	t.Helper()
	f := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(f, []byte(key+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{Repository: reg.Host() + "/kybernate", PlainHTTP: true, SigningKeyFile: f})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSignedImages(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	key := strings.Repeat("k", 40)
	signer := signingClient(t, reg, key)
	ref := signer.ModelRef("team", "llm", "1a2b3c4d5e", "abcdef012345")
	if _, err := signer.Push(ctx, image(t), ref, map[string]string{AnnotationProfile: "abcdef012345"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := signingClient(t, reg, key).Pull(ctx, ref, filepath.Join(t.TempDir(), "ok"), nil); err != nil {
		t.Fatalf("a signed image was refused: %v", err)
	}
	if _, err := signingClient(t, reg, strings.Repeat("x", 40)).Pull(ctx, ref, filepath.Join(t.TempDir(), "other"), nil); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("another key accepted the image: %v", err)
	}

	// An image pushed without the key, for example by someone with access
	// to the registry only.
	unsigned := client(t, reg)
	other := unsigned.ModelRef("team", "llm", "1a2b3c4d5e", "000000000000")
	if _, err := unsigned.Push(ctx, image(t), other, map[string]string{AnnotationProfile: "000000000000"}, nil); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "unsigned")
	if _, err := signingClient(t, reg, key).Pull(ctx, other, dst, nil); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("an unsigned image was accepted: %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("files of an unsigned image were downloaded")
	}

	// A signed image copied to the repository of another model.
	moved := signer.ModelRef("team", "other", "1a2b3c4d5e", "abcdef012345")
	if _, err := unsigned.Push(ctx, image(t), moved, map[string]string{AnnotationProfile: "abcdef012345"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := signingClient(t, reg, key).Pull(ctx, moved, filepath.Join(t.TempDir(), "moved"), nil); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("an image without a signature for its repository was accepted: %v", err)
	}

	if _, err := New(Config{Repository: reg.Host() + "/kybernate", SigningKeyFile: filepath.Join(t.TempDir(), "missing")}); err == nil {
		t.Fatal("a missing key file was accepted")
	}
}

// Whoever may only push to the registry can point a tag at another signed
// image of the same repository, but cannot make a node accept it.
func TestSignatureCoversTheTag(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	c := signingClient(t, reg, strings.Repeat("k", 40))
	old, current := c.ModelRef("team", "llm", "aaaaaaaaaa", "profile"), c.ModelRef("team", "llm", "bbbbbbbbbb", "profile")
	if _, err := c.Push(ctx, image(t), old, map[string]string{AnnotationProfile: "profile"}, nil); err != nil {
		t.Fatal(err)
	}
	r, err := remote.NewRepository(reg.Host() + "/kybernate/models/team/llm")
	if err != nil {
		t.Fatal(err)
	}
	r.PlainHTTP = true
	desc, err := r.Resolve(ctx, "aaaaaaaaaa-profile")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Tag(ctx, desc, "bbbbbbbbbb-profile"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pull(ctx, current, filepath.Join(t.TempDir(), "x"), nil); !errors.Is(err, ErrUnsigned) {
		t.Fatalf("an old image was accepted under the tag of the current template: %v", err)
	}
	if _, err := c.Pull(ctx, old, filepath.Join(t.TempDir(), "y"), nil); err != nil {
		t.Fatal(err)
	}
}

func TestPullRefusesInvalidSizes(t *testing.T) {
	reg := registrytest.New()
	defer reg.Close()
	ctx := context.Background()
	c := client(t, reg)
	ref := c.ModelRef("team", "llm", "a", "p")
	if _, err := c.Push(ctx, image(t), ref, nil, nil); err != nil {
		t.Fatal(err)
	}
	r, err := remote.NewRepository(reg.Host() + "/kybernate/models/team/llm")
	if err != nil {
		t.Fatal(err)
	}
	r.PlainHTTP = true
	_, b, err := oras.FetchBytes(ctx, r, "a-p", oras.DefaultFetchBytesOptions)
	if err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{-1 << 40, 1<<63 - 1} {
		var m ocispec.Manifest
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		m.Layers[len(m.Layers)-1].Size = size
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		d := content.NewDescriptorFromBytes(ocispec.MediaTypeImageManifest, raw)
		if err := r.PushReference(ctx, d, strings.NewReader(string(raw)), "a-p"); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(t.TempDir(), "x")
		_, err = c.Pull(ctx, ref, dst, func(_ map[string]string, size int64) error {
			t.Errorf("size %d passed on", size)
			return nil
		})
		if !errors.Is(err, ErrCorrupt) {
			t.Errorf("size %d: %v", size, err)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Error("files were written")
		}
	}
}

// countingFile records how much was written between two flushes at most.
type countingFile struct{ dirty, most int }

func (c *countingFile) Write(b []byte) (int, error) {
	c.dirty += len(b)
	c.most = max(c.most, c.dirty)
	return len(b), nil
}

func (c *countingFile) Sync() error { c.dirty = 0; return nil }

func TestAFetchedFileDoesNotPileUpInMemory(t *testing.T) {
	f := &countingFile{}
	n, err := io.Copy(&flushingWriter{f: f}, io.LimitReader(zeros{}, 100<<20))
	if err != nil || n != 100<<20 {
		t.Fatalf("copied %d, %v", n, err)
	}
	if f.most > flushEvery+(1<<20) {
		t.Fatalf("%d bytes waited to be written", f.most)
	}
}

type zeros struct{}

func (zeros) Read(b []byte) (int, error) { clear(b); return len(b), nil }

func TestTagsOfAnUnknownRepositoryAreNone(t *testing.T) {
	status := http.StatusNotFound
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry"}]}`))
	}))
	defer srv.Close()
	c, err := New(Config{Repository: strings.TrimPrefix(srv.URL, "http://") + "/kyb", PlainHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	if tags, err := c.Tags(context.Background(), c.ModelRepository("team", "none")); err != nil || len(tags) != 0 {
		t.Fatalf("tags %v, %v", tags, err)
	}
	status = http.StatusForbidden
	if _, err := c.Tags(context.Background(), c.ModelRepository("team", "none")); err == nil {
		t.Fatal("a refused request counts as no images")
	}
}
