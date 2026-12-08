// Package profile describes a node as far as a checkpoint written on it
// depends on it. A CRIU and CUDA checkpoint restores only on a node with
// the same GPU chip, the CPU features glibc chose its routines for, the same
// kernel, driver and tools, and the same masks containerd puts on a
// container's /sys: one per CPU with thermal_throttle, and powercap. Images
// move between nodes only when all of that is equal.
package profile

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// Reader reads the profile of the node it runs on. The node agent runs in
// the host's PID namespace and sees the host's files under /proc/1/root.
type Reader struct {
	// Proc is the proc file system, /proc by default.
	Proc string
	// Sys is the sys file system, /sys by default.
	Sys string
	// HostRoot is the host's root directory, Proc/1/root by default.
	HostRoot string
	// CUDACheckpoint is the path of cuda-checkpoint inside the agent's
	// container, read directly.
	CUDACheckpoint string
}

func (r Reader) proc() string {
	if r.Proc != "" {
		return r.Proc
	}
	return "/proc"
}

func (r Reader) sys() string {
	if r.Sys != "" {
		return r.Sys
	}
	return "/sys"
}

func (r Reader) hostRoot() string {
	if r.HostRoot != "" {
		return r.HostRoot
	}
	return filepath.Join(r.proc(), "1", "root")
}

// hostPath lists the directories searched for criu on the host, those of the
// shim's PATH.
var hostPath = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// Read returns the profile. driver is the driver version and chips the PCI
// device IDs of the node's GPUs, both from the inventory.
func (r Reader) Read(driver string, chips []string) v1alpha1.NodeProfile {
	p := v1alpha1.NodeProfile{Driver: driver, ImageFormat: ImageFormat}
	var missing []string
	miss := func(what string) { missing = append(missing, what) }

	if b, err := os.ReadFile(filepath.Join(r.proc(), "sys", "kernel", "osrelease")); err == nil {
		p.Kernel = strings.TrimSpace(string(b))
	}
	if p.Kernel == "" {
		miss("kernel")
	}
	if p.Driver == "" {
		miss("driver")
	}
	for _, c := range chips {
		if c != "" && !slices.Contains(p.GPUChips, c) {
			p.GPUChips = append(p.GPUChips, c)
		}
	}
	slices.Sort(p.GPUChips)
	if len(p.GPUChips) == 0 {
		miss("gpuChips")
	}
	cpu, flags, n := cpuInfo(filepath.Join(r.proc(), "cpuinfo"))
	p.CPU, p.CPUFlags, p.CPUs = cpu, flags, n
	if p.CPU == "" || p.CPUFlags == "" || p.CPUs == 0 {
		miss("cpu")
	}
	throttle, _ := filepath.Glob(filepath.Join(r.sys(), "devices", "system", "cpu", "cpu[0-9]*", "thermal_throttle"))
	p.ThermalThrottleCPUs = int32(len(throttle))
	if _, err := os.Stat(filepath.Join(r.sys(), "devices", "virtual", "powercap")); err == nil {
		p.Powercap = true
	}
	root := r.hostRoot()
	if path := find(root, "criu", hostPath); path != "" {
		p.CRIU = fileHash(path)
	}
	if p.CRIU == "" {
		miss("criu")
	}
	if path := r.runc(root); path != "" {
		p.Runc = fileHash(path)
	}
	if p.Runc == "" {
		miss("runc")
	}
	if r.CUDACheckpoint != "" {
		p.CUDACheckpoint = fileHash(r.CUDACheckpoint)
	}
	if p.CUDACheckpoint == "" {
		miss("cudaCheckpoint")
	}
	p.Missing = missing
	p.Complete = len(missing) == 0
	p.Hash = Hash(p)
	return p
}

// ImageFormat is the version of the format of the images Kybernate writes to
// disk and pushes to the registry. Raise it when the shim or the node agent
// can no longer restore images written by an older version; a node then
// builds its images again. Releases that keep the format leave it alone, so
// that images survive updates of Kybernate.
const ImageFormat = 1

// Hash identifies a profile: the first 12 hex digits of the SHA-256 of its
// values.
func Hash(p v1alpha1.NodeProfile) string {
	p.Hash, p.Complete, p.Missing = "", false, nil
	b, _ := json.Marshal(p)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:12]
}

// runc finds the runc that containerd runs: in the PATH of the containerd
// process, which is where the shim looks for it, or else in the usual
// directories.
func (r Reader) runc(root string) string {
	if dirs := r.containerdPath(); len(dirs) > 0 {
		if p := find(root, "runc", dirs); p != "" {
			return p
		}
	}
	return find(root, "runc", hostPath)
}

// containerdPath returns the directories of the PATH of the containerd
// process, or nil.
func (r Reader) containerdPath() []string {
	entries, err := os.ReadDir(r.proc())
	if err != nil {
		return nil
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		comm, err := os.ReadFile(filepath.Join(r.proc(), e.Name(), "comm"))
		if err != nil || strings.TrimSpace(string(comm)) != "containerd" {
			continue
		}
		env, err := os.ReadFile(filepath.Join(r.proc(), e.Name(), "environ"))
		if err != nil {
			continue
		}
		for _, kv := range strings.Split(string(env), "\x00") {
			if v, ok := strings.CutPrefix(kv, "PATH="); ok {
				return filepath.SplitList(v)
			}
		}
	}
	return nil
}

// find returns the path below root of the first regular file name in dirs.
func find(root, name string, dirs []string) string {
	for _, d := range dirs {
		if !filepath.IsAbs(d) {
			continue
		}
		p := filepath.Join(root, d, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
			return p
		}
	}
	return ""
}

// fileHash returns the first 12 hex digits of the SHA-256 of a file, or "".
func fileHash(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// cpuInfo returns the vendor and model of the CPUs, a hash of the flags of
// the first CPU and the number of CPUs.
func cpuInfo(path string) (cpu, flags string, n int32) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", 0
	}
	defer func() { _ = f.Close() }()
	var vendor, model, flagLine string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "processor":
			n++
		case "vendor_id":
			if vendor == "" {
				vendor = v
			}
		case "model name":
			if model == "" {
				model = v
			}
		case "flags", "Features":
			if flagLine == "" {
				flagLine = v
			}
		}
	}
	if flagLine != "" {
		fs := strings.Fields(flagLine)
		slices.Sort(fs)
		sum := sha256.Sum256([]byte(strings.Join(fs, " ")))
		flags = hex.EncodeToString(sum[:])[:12]
	}
	return strings.TrimSpace(vendor + " " + model), flags, n
}
