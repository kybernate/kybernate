package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestWriteMeta(t *testing.T) {
	dir := t.TempDir()
	spec := &specs.Spec{
		Process:     &specs.Process{Env: []string{"PATH=/bin", "CUDA_VISIBLE_DEVICES=GPU-a,GPU-b,GPU-c"}},
		Annotations: map[string]string{"kybernate.io/gpu-count": "2"},
	}
	if err := writeMeta(spec, dir, nil, false); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if err != nil {
		t.Fatal(err)
	}
	var m meta
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(m.GPUs, []string{"GPU-a", "GPU-b", "GPU-c"}) || m.GPUCount != 2 {
		t.Fatalf("meta = %+v", m)
	}
}

func TestWriteMetaPrefersTheAnnotation(t *testing.T) {
	dir := t.TempDir()
	spec := &specs.Spec{
		Process:     &specs.Process{Env: []string{"CUDA_VISIBLE_DEVICES=0,1"}},
		Annotations: map[string]string{"kybernate.io/visible-gpus": "GPU-a,GPU-b"},
	}
	if err := writeMeta(spec, dir, nil, false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, metaFile))
	var m meta
	_ = json.Unmarshal(b, &m)
	if !slices.Equal(m.GPUs, []string{"GPU-a", "GPU-b"}) {
		t.Fatalf("meta = %+v", m)
	}
}

// A symlink in place of a device node is replaced by the node; the file it
// points to keeps its mode.
func TestMakeDeviceDoesNotFollowSymlinks(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("mknod needs root")
	}
	root, outside := t.TempDir(), t.TempDir()
	victim := filepath.Join(outside, "shadow")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "dev/nvidia0")); err != nil {
		t.Fatal(err)
	}
	r, err := openRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	mode := os.FileMode(0o666)
	if err := makeDevice(r, specs.LinuxDevice{Path: "/dev/nvidia0", Type: "c", Major: 1, Minor: 3, FileMode: &mode}); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o600 {
		t.Fatalf("the mode outside the root changed: %v", fi.Mode())
	}
	fi, err := os.Lstat(filepath.Join(root, "dev/nvidia0"))
	if err != nil || fi.Mode()&os.ModeCharDevice == 0 || fi.Mode().Perm() != 0o666 {
		t.Fatalf("no device node: %v %v", fi, err)
	}
}
