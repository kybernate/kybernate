package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"golang.org/x/sys/unix"
)

// tarDir writes the regular files, directories and symlinks below root.
// Overlay whiteouts and other special files are skipped. Other processes
// may change the tree meanwhile, so every entry is opened without following
// symlinks and described by the handle that is read. It returns the size of
// the archive and whether it holds sparse files.
func tarDir(root, dst string) (size int64, sparse bool, err error) {
	out, err := os.Create(dst)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = out.Close() }() // closed below on success
	limit, err := room(out)
	if err != nil {
		return 0, false, err
	}
	dir, err := os.OpenFile(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = dir.Close() }()
	lw := &limitedWriter{w: out, left: limit}
	t := &tree{tw: tar.NewWriter(lw)}
	if err := t.add(dir, ""); err != nil {
		return 0, false, err
	}
	if err := t.tw.Close(); err != nil {
		return 0, false, err
	}
	return limit - lw.left, t.sparse, out.Close()
}

// tree writes a directory tree into an archive.
type tree struct {
	tw     *tar.Writer
	sparse bool // a file with holes was written
}

// gone reports errors of an entry that was removed or replaced meanwhile.
func gone(err error) bool {
	return errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
}

func (t *tree) add(dir *os.File, prefix string) error {
	names, err := dir.Readdirnames(-1)
	if err != nil {
		return err
	}
	slices.Sort(names)
	dfd := int(dir.Fd())
	for _, n := range names {
		rel := filepath.Join(prefix, n)
		var st unix.Stat_t
		if err := unix.Fstatat(dfd, n, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if gone(err) {
				continue
			}
			return err
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			fd, err := unix.Openat(dfd, n, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			if err != nil {
				if gone(err) {
					continue
				}
				return err
			}
			sub := os.NewFile(uintptr(fd), rel)
			err = unix.Fstat(fd, &st)
			if err == nil {
				err = t.tw.WriteHeader(header(&st, rel, tar.TypeDir, ""))
			}
			if err == nil {
				err = t.add(sub, rel)
			}
			_ = sub.Close()
			if err != nil {
				return err
			}
		case unix.S_IFREG:
			// O_NONBLOCK: a FIFO swapped in meanwhile must not block the open.
			fd, err := unix.Openat(dfd, n, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			if err != nil {
				if gone(err) {
					continue
				}
				return err
			}
			f := os.NewFile(uintptr(fd), rel)
			err = unix.Fstat(fd, &st)
			if err == nil && st.Mode&unix.S_IFMT == unix.S_IFREG {
				var holes bool
				holes, err = tarFile(t.tw, f, header(&st, rel, tar.TypeReg, ""))
				t.sparse = t.sparse || holes
			}
			_ = f.Close() // read only
			if err != nil {
				return fmt.Errorf("%s: %w", rel, err)
			}
		case unix.S_IFLNK:
			link, err := readlinkAt(dfd, n)
			if err != nil {
				if gone(err) || errors.Is(err, unix.EINVAL) {
					continue
				}
				return err
			}
			if err := t.tw.WriteHeader(header(&st, rel, tar.TypeSymlink, link)); err != nil {
				return err
			}
		}
	}
	return nil
}

func readlinkAt(dfd int, name string) (string, error) {
	for size := 256; ; size *= 2 {
		b := make([]byte, size)
		n, err := unix.Readlinkat(dfd, name, b)
		if err != nil {
			return "", err
		}
		if n < size {
			return string(b[:n]), nil
		}
	}
}

func header(st *unix.Stat_t, name string, typ byte, link string) *tar.Header {
	h := &tar.Header{
		Typeflag:   typ,
		Name:       name,
		Linkname:   link,
		Mode:       int64(st.Mode & 0o7777),
		Uid:        int(st.Uid),
		Gid:        int(st.Gid),
		ModTime:    time.Unix(st.Mtim.Unix()),
		AccessTime: time.Unix(st.Atim.Unix()),
		ChangeTime: time.Unix(st.Ctim.Unix()),
	}
	if typ == tar.TypeReg {
		h.Size = st.Size
	}
	return h
}

// untarIfPresent extracts the archive src into root. Symlinks in root are
// resolved inside it, as if root were /: an image may link /var/run to
// /run, which must not reach the host's /run. An entry replaces what is in
// its place, and its last component is never followed.
func untarIfPresent(src, root string) error {
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	r, err := openRoot(root)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	tr := tar.NewReader(in)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		default:
			continue
		}
		if filepath.Clean("/"+h.Name) == "/" {
			continue
		}
		if err := untarEntry(r, h, tr); err != nil {
			return fmt.Errorf("%s: %w", h.Name, err)
		}
	}
}

func untarEntry(root *os.File, h *tar.Header, content io.Reader) error {
	mode := uint32(fs.FileMode(h.Mode).Perm())
	if h.Typeflag == tar.TypeDir {
		// Symlinks are followed inside the root, also for the directory
		// itself, and its metadata is set through the handle.
		d, err := openDir(root, h.Name, true, fs.FileMode(mode))
		if err != nil {
			return err
		}
		defer func() { _ = d.Close() }()
		_ = d.Chown(h.Uid, h.Gid)
		_ = d.Chmod(fs.FileMode(mode))
		if !h.ModTime.IsZero() {
			atime := h.AccessTime
			if atime.IsZero() {
				atime = h.ModTime
			}
			_ = unix.Futimes(int(d.Fd()), []unix.Timeval{unix.NsecToTimeval(atime.UnixNano()), unix.NsecToTimeval(h.ModTime.UnixNano())})
		}
		return nil
	}
	dirName, name, err := splitPath(h.Name)
	if err != nil {
		return err
	}
	dir, err := openDir(root, dirName, true, 0o755)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	dfd := int(dir.Fd())
	switch h.Typeflag {
	case tar.TypeReg:
		flags := unix.O_WRONLY | unix.O_NOFOLLOW | unix.O_CLOEXEC
		if h.PAXRecords[paxContinued] == "" {
			_ = unix.Unlinkat(dfd, name, 0)
			flags |= unix.O_CREAT | unix.O_EXCL
		} else {
			// More data of the sparse file the entry before created. Should
			// another container have put a FIFO there, do not wait for it.
			flags |= unix.O_NONBLOCK
		}
		fd, err := unix.Openat(dfd, name, flags, mode)
		if err != nil {
			return err
		}
		f := os.NewFile(uintptr(fd), name)
		err = untarFile(f, h, content)
		_ = f.Chown(h.Uid, h.Gid)
		_ = f.Chmod(fs.FileMode(mode))
		if err == nil && !h.ModTime.IsZero() {
			atime := h.AccessTime
			if atime.IsZero() {
				atime = h.ModTime
			}
			_ = unix.Futimes(fd, []unix.Timeval{unix.NsecToTimeval(atime.UnixNano()), unix.NsecToTimeval(h.ModTime.UnixNano())})
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	case tar.TypeSymlink:
		_ = unix.Unlinkat(dfd, name, 0)
		if err := unix.Symlinkat(h.Linkname, dfd, name); err != nil {
			return err
		}
		_ = unix.Fchownat(dfd, name, h.Uid, h.Gid, unix.AT_SYMLINK_NOFOLLOW)
	}
	return nil
}
