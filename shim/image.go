package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

const (
	// metaFile describes an image for whoever restores it. It is written
	// last: an image without it is not complete.
	metaFile = "kybernate-meta.json"
	// sparseMetaFile takes the place of metaFile in images whose archives
	// have sparse files. Shims up to v0.12 would restore those with the wrong
	// content; they look for metaFile and refuse the image instead.
	sparseMetaFile = "kybernate-meta-sparse.json"
)

// meta describes an image: the GPUs its processes saw, in their order, and
// how many of them the container leased.
type meta struct {
	GPUs     []string `json:"gpus"`
	GPUCount int      `json:"gpuCount,omitempty"`
	// Archives are the sizes of the archives of the image. Images written by
	// shims up to v0.12 have none.
	Archives map[string]int64 `json:"archives"`
}

// writeMeta writes the meta file of an image into dir. The GPUs come from
// the node agent's annotation; CUDA_VISIBLE_DEVICES may hold ordinals.
func writeMeta(spec *specs.Spec, dir string, archives map[string]int64, sparse bool) error {
	m := meta{Archives: archives}
	if v := spec.Annotations["kybernate.io/visible-gpus"]; v != "" {
		m.GPUs = strings.Split(v, ",")
	} else if spec.Process != nil {
		for _, e := range spec.Process.Env {
			if v, ok := strings.CutPrefix(e, "CUDA_VISIBLE_DEVICES="); ok && v != "" {
				m.GPUs = strings.Split(v, ",")
			}
		}
	}
	if n, err := strconv.Atoi(spec.Annotations["kybernate.io/gpu-count"]); err == nil {
		m.GPUCount = n
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	name := metaFile
	if sparse {
		name = sparseMetaFile
	}
	tmp := filepath.Join(dir, "."+name)
	if err := os.WriteFile(tmp, b, 0o644); err != nil { // #nosec G306 -- no secrets, in a 0700 directory
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, name))
}

// checkImage refuses an image that is not complete.
func checkImage(dir string) error {
	b, err := os.ReadFile(filepath.Join(dir, metaFile))
	if errors.Is(err, os.ErrNotExist) {
		b, err = os.ReadFile(filepath.Join(dir, sparseMetaFile))
	}
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("it is not a Kybernate image or was not written completely")
	}
	if err != nil {
		return err
	}
	var m meta
	if err := json.Unmarshal(b, &m); err != nil {
		return fmt.Errorf("reading its description: %w", err)
	}
	for _, name := range []string{rootfsDiff, shmContent} {
		if err := checkArchive(filepath.Join(dir, name), m.Archives, name); err != nil {
			return err
		}
	}
	return nil
}

// checkArchive checks an archive against the sizes in the description of
// the image. If that has none, the image is from an older shim, which could
// leave a cut off archive: a complete one ends with two empty blocks.
func checkArchive(path string, archives map[string]int64, name string) error {
	f, err := os.Open(path)
	want, listed := archives[name]
	if errors.Is(err, os.ErrNotExist) {
		if listed {
			return fmt.Errorf("%s is missing", name)
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if archives != nil {
		if !listed || fi.Size() != want {
			return fmt.Errorf("%s is not complete: %d bytes, want %d", name, fi.Size(), want)
		}
		return nil
	}
	end := make([]byte, 1024)
	if _, err := f.ReadAt(end, fi.Size()-int64(len(end))); err != nil && err != io.EOF {
		return fmt.Errorf("%s is not complete", name)
	}
	if fi.Size() < int64(len(end)) || slices.ContainsFunc(end, func(b byte) bool { return b != 0 }) {
		return fmt.Errorf("%s is not complete", name)
	}
	return nil
}
