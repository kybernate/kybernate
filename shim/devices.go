package main

import (
	"fmt"
	"os"
	"path/filepath"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
)

// gpuNodes are the device nodes that differ between GPUs.
var gpuNodes = []string{"/dev/nvidia[0-9]*", "/dev/dri/card[0-9]*", "/dev/dri/renderD[0-9]*"}

// syncDevices makes /dev of a restored container match the devices of its
// spec. The container's processes already run and may change its /dev
// meanwhile, so everything happens through handles inside its root.
func syncDevices(pid uint32, spec *specs.Spec) error {
	if spec.Linux == nil {
		return nil
	}
	root, err := openRoot(fmt.Sprintf("/proc/%d/root", pid))
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	want := map[string]bool{}
	for _, d := range spec.Linux.Devices {
		want[filepath.Clean(d.Path)] = true
	}
	for _, pat := range gpuNodes {
		dirName, glob := filepath.Split(pat)
		dir, err := openDir(root, dirName, false, 0)
		if err != nil {
			continue
		}
		names, _ := dir.Readdirnames(-1)
		for _, n := range names {
			if ok, _ := filepath.Match(glob, n); ok && !want[filepath.Join(dirName, n)] {
				_ = unix.Unlinkat(int(dir.Fd()), n, 0)
			}
		}
		_ = dir.Close()
	}
	for _, d := range spec.Linux.Devices {
		if err := makeDevice(root, d); err != nil {
			return err
		}
	}
	return nil
}

// makeDevice creates the device node d inside root unless it is there.
func makeDevice(root *os.File, d specs.LinuxDevice) error {
	dirName, name, err := splitPath(d.Path)
	if err != nil {
		return err
	}
	dir, err := openDir(root, dirName, true, 0o755)
	if err != nil {
		return fmt.Errorf("directory of %s: %w", d.Path, err)
	}
	defer func() { _ = dir.Close() }()
	dfd := int(dir.Fd())
	typ := uint32(unix.S_IFCHR)
	if d.Type == "b" {
		typ = unix.S_IFBLK
	}
	dev := unix.Mkdev(uint32(d.Major), uint32(d.Minor))
	var st unix.Stat_t
	if unix.Fstatat(dfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == typ && st.Rdev == dev {
		return nil
	}
	_ = unix.Unlinkat(dfd, name, 0)
	mode := uint32(0o666)
	if d.FileMode != nil {
		mode = uint32(*d.FileMode) & 0o7777
	}
	if err := unix.Mknodat(dfd, name, typ|mode, int(dev)); err != nil {
		return fmt.Errorf("mknod %s: %w", d.Path, err)
	}
	_ = chmodAt(dir, name, mode)
	uid, gid := 0, 0
	if d.UID != nil {
		uid = int(*d.UID)
	}
	if d.GID != nil {
		gid = int(*d.GID)
	}
	_ = unix.Fchownat(dfd, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW)
	return nil
}
