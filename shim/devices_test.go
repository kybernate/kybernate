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
	if err := writeMeta(spec, dir); err != nil {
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
	if err := writeMeta(spec, dir); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(filepath.Join(dir, metaFile))
	var m meta
	_ = json.Unmarshal(b, &m)
	if !slices.Equal(m.GPUs, []string{"GPU-a", "GPU-b"}) {
		t.Fatalf("meta = %+v", m)
	}
}
