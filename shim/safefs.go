package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	pathrs "github.com/cyphar/filepath-securejoin/pathrs-lite"
	"golang.org/x/sys/unix"
)

// The shim works as root in directories that the processes of a container
// can change at the same time: the /dev of a running restored container, the
// /dev/shm of a pod, a container's rootfs. A path checked first and used
// afterwards could meanwhile lead through a symlink onto the host. So every
// directory is opened as a handle resolved inside the root, and the last
// component of a path is used only with *at calls that never follow it.

// openRoot opens the directory a tree is confined to.
func openRoot(root string) (*os.File, error) {
	return os.OpenFile(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// openDir opens the directory dir inside root for *at calls, resolving
// symlinks as if root were /. With create it creates missing directories
// with mode.
func openDir(root *os.File, dir string, create bool, mode os.FileMode) (*os.File, error) {
	dir = filepath.Clean("/" + dir)
	if dir == "/" {
		return pathrs.Reopen(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
	}
	var h *os.File
	var err error
	if create {
		h, err = pathrs.MkdirAllHandle(root, dir, mode)
	} else {
		h, err = pathrs.OpenatInRoot(root, dir)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = h.Close() }()
	return pathrs.Reopen(h, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC)
}

// splitPath cuts a path inside a root into its directory and last component.
func splitPath(p string) (dir, name string, err error) {
	p = filepath.Clean("/" + p)
	dir, name = filepath.Split(p)
	if name == "" {
		return "", "", fmt.Errorf("%q names no entry", p)
	}
	return dir, name, nil
}

// chmodAt changes the mode of name in dir without following a symlink.
// fchmodat2 does that since Linux 6.6; before, the mode is changed through
// an O_PATH handle of name, which is never a symlink.
func chmodAt(dir *os.File, name string, mode uint32) error {
	err := unix.Fchmodat(int(dir.Fd()), name, mode, unix.AT_SYMLINK_NOFOLLOW)
	if !errors.Is(err, unix.EOPNOTSUPP) && !errors.Is(err, unix.ENOSYS) {
		return err
	}
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return nil
	}
	return unix.Chmod(fmt.Sprintf("/proc/self/fd/%d", fd), mode)
}
