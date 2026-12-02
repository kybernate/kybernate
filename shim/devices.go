package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

// gpuNodes are the device nodes that differ between GPUs.
var gpuNodes = []string{"/dev/nvidia[0-9]*", "/dev/dri/card[0-9]*", "/dev/dri/renderD[0-9]*"}

// syncDevices makes /dev of a restored container match the devices of its spec.
func syncDevices(pid uint32, spec *specs.Spec) error {
	if spec.Linux == nil {
		return nil
	}
	root := fmt.Sprintf("/proc/%d/root", pid)
	want := map[string]bool{}
	for _, d := range spec.Linux.Devices {
		want[d.Path] = true
	}
	for _, pat := range gpuNodes {
		matches, _ := filepath.Glob(root + pat)
		for _, m := range matches {
			if !want[strings.TrimPrefix(m, root)] {
				_ = os.Remove(m)
			}
		}
	}
	for _, d := range spec.Linux.Devices {
		p := root + d.Path
		dev := unix.Mkdev(uint32(d.Major), uint32(d.Minor))
		var st unix.Stat_t
		if unix.Stat(p, &st) == nil && st.Rdev == dev {
			continue
		}
		_ = os.Remove(p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := uint32(0o666)
		if d.FileMode != nil {
			mode = uint32(*d.FileMode) & 0o7777
		}
		typ := uint32(unix.S_IFCHR)
		if d.Type == "b" {
			typ = unix.S_IFBLK
		}
		if err := unix.Mknod(p, typ|mode, int(dev)); err != nil {
			return fmt.Errorf("mknod %s: %w", d.Path, err)
		}
		_ = unix.Chmod(p, mode)
		uid, gid := 0, 0
		if d.UID != nil {
			uid = int(*d.UID)
		}
		if d.GID != nil {
			gid = int(*d.GID)
		}
		_ = os.Lchown(p, uid, gid)
	}
	return nil
}

// metaFile describes an image for whoever restores it.
const metaFile = "kybernate-meta.json"

// meta describes an image: the GPUs its processes saw, in their order, and
// how many of them the container leased.
type meta struct {
	GPUs     []string `json:"gpus"`
	GPUCount int      `json:"gpuCount,omitempty"`
}

// writeMeta writes the meta file of an image into dir. The GPUs come from
// the node agent's annotation; CUDA_VISIBLE_DEVICES may hold ordinals.
func writeMeta(spec *specs.Spec, dir string) error {
	var m meta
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
	return os.WriteFile(filepath.Join(dir, metaFile), b, 0o644)
}
