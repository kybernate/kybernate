package profile

import (
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// node builds a fake /proc, /sys and host root.
func node(t *testing.T, cpus int, throttle, powercap bool, flags string) Reader {
	t.Helper()
	d := t.TempDir()
	r := Reader{Proc: filepath.Join(d, "proc"), Sys: filepath.Join(d, "sys"), HostRoot: filepath.Join(d, "host"),
		CUDACheckpoint: filepath.Join(d, "cuda-checkpoint")}
	write(t, filepath.Join(r.Proc, "sys", "kernel", "osrelease"), "7.0.0-15-generic\n")
	info := ""
	for i := 0; i < cpus; i++ {
		info += "processor\t: " + string(rune('0'+i)) + "\nvendor_id\t: GenuineIntel\nmodel name\t: Intel(R) Xeon(R) CPU E5-2630L 0\nflags\t\t: " + flags + "\n\n"
		if throttle {
			write(t, filepath.Join(r.Sys, "devices", "system", "cpu", "cpu"+string(rune('0'+i)), "thermal_throttle", "core_throttle_count"), "0")
		}
	}
	write(t, filepath.Join(r.Proc, "cpuinfo"), info)
	if powercap {
		write(t, filepath.Join(r.Sys, "devices", "virtual", "powercap", "intel-rapl", "enabled"), "1")
	}
	write(t, filepath.Join(r.HostRoot, "usr", "sbin", "criu"), "criu 4.2")
	write(t, filepath.Join(r.HostRoot, "var", "lib", "k3s", "bin", "runc"), "runc 1.4")
	write(t, filepath.Join(r.Proc, "4242", "comm"), "containerd\n")
	write(t, filepath.Join(r.Proc, "4242", "environ"), "HOME=/root\x00PATH=/var/lib/k3s/bin:/usr/bin\x00")
	write(t, r.CUDACheckpoint, "cuda-checkpoint 580")
	return r
}

func TestRead(t *testing.T) {
	r := node(t, 4, true, true, "sse avx fpu")
	p := r.Read("580.65", []string{"0x2504", "0x2504", ""})
	if !p.Complete || len(p.Missing) != 0 {
		t.Fatalf("incomplete: %v", p.Missing)
	}
	if p.Kernel != "7.0.0-15-generic" || p.CPUs != 4 || p.ThermalThrottleCPUs != 4 || !p.Powercap ||
		p.CPU != "GenuineIntel Intel(R) Xeon(R) CPU E5-2630L 0" || len(p.GPUChips) != 1 || p.CRIU == "" || p.Runc == "" || p.CUDACheckpoint == "" {
		t.Fatalf("profile %+v", p)
	}
	if len(p.Hash) != 12 {
		t.Fatalf("hash %q", p.Hash)
	}
	if p.ImageFormat != ImageFormat {
		t.Fatalf("image format %d", p.ImageFormat)
	}
	// A new image format changes the hash, so that images of the old one
	// are built again.
	next := p
	next.ImageFormat++
	if Hash(next) == p.Hash {
		t.Fatal("the image format does not change the hash")
	}
	// The same node gives the same hash; the order of the flags does not matter.
	same := node(t, 4, true, true, "fpu avx sse").Read("580.65", []string{"0x2504"})
	if same.Hash != p.Hash {
		t.Fatalf("equal nodes, different hashes: %s %s", p.Hash, same.Hash)
	}
	// Every difference S1 found changes the hash.
	for name, other := range map[string]string{
		"chip":     node(t, 4, true, true, "sse avx fpu").Read("580.65", []string{"0x2487"}).Hash,
		"flags":    node(t, 4, true, true, "sse fpu").Read("580.65", []string{"0x2504"}).Hash,
		"cpus":     node(t, 3, true, true, "sse avx fpu").Read("580.65", []string{"0x2504"}).Hash,
		"throttle": node(t, 4, false, true, "sse avx fpu").Read("580.65", []string{"0x2504"}).Hash,
		"powercap": node(t, 4, true, false, "sse avx fpu").Read("580.65", []string{"0x2504"}).Hash,
		"driver":   node(t, 4, true, true, "sse avx fpu").Read("610.10", []string{"0x2504"}).Hash,
	} {
		if other == p.Hash {
			t.Errorf("a different %s gives the same hash", name)
		}
	}
}

func TestIncomplete(t *testing.T) {
	r := node(t, 2, false, false, "sse")
	if err := os.Remove(filepath.Join(r.HostRoot, "usr", "sbin", "criu")); err != nil {
		t.Fatal(err)
	}
	p := r.Read("", nil)
	if p.Complete || len(p.Missing) != 3 {
		t.Fatalf("missing %v", p.Missing)
	}
}

func TestRuncFallsBackToTheUsualPath(t *testing.T) {
	r := node(t, 1, false, false, "sse")
	if err := os.RemoveAll(filepath.Join(r.Proc, "4242")); err != nil {
		t.Fatal(err)
	}
	if p := r.Read("1", []string{"x"}); p.Runc != "" {
		t.Fatalf("found runc outside the PATH: %q", p.Runc)
	}
	write(t, filepath.Join(r.HostRoot, "usr", "bin", "runc"), "distro runc")
	if p := r.Read("1", []string{"x"}); p.Runc == "" || !p.Complete {
		t.Fatalf("runc in /usr/bin not found: %+v", p)
	}
}
