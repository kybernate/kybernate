package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A container can create a file of many terabytes that takes no room, by
// seeking or truncating. Such a file is archived without its holes, as one
// or more entries of the same name in a row. The content of each is the data
// of the ranges in its record paxSparse, "<size>;<offset>,<length>;…", where
// size is the size of the whole file. Every entry after the first has the
// record paxContinued. A file without holes is a plain entry.
const (
	paxSparse    = "KYBERNATE.sparse"
	paxContinued = "KYBERNATE.continued"

	// maxRanges is the number of ranges per entry. It bounds the memory for
	// them and keeps the record far below the 1 MiB archive/tar reads.
	maxRanges = 1024
)

// extent is a range of a file that holds data.
type extent struct{ off, len int64 }

// extents returns the next ranges with data of f from off on, at most
// maxRanges, and where to go on; next is size at the end of the file.
func extents(f *os.File, off, size int64) (out []extent, next int64, err error) {
	fd := int(f.Fd())
	for off < size && len(out) < maxRanges {
		start, err := unix.Seek(fd, off, unix.SEEK_DATA)
		if errors.Is(err, unix.ENXIO) { // only a hole is left
			return out, size, nil
		}
		if errors.Is(err, unix.EINVAL) { // the file system knows no holes
			return append(out, extent{off, size - off}), size, nil
		}
		if err != nil {
			return nil, 0, err
		}
		if start >= size {
			return out, size, nil
		}
		end, err := unix.Seek(fd, start, unix.SEEK_HOLE)
		if err != nil && !errors.Is(err, unix.ENXIO) {
			return nil, 0, err
		}
		if err != nil || end > size {
			end = size
		}
		if end <= start { // punched meanwhile
			off = start + 1
			continue
		}
		out = append(out, extent{start, end - start})
		off = end
	}
	return out, min(off, size), nil
}

// tarFile writes the regular file f with the header h. It reports whether it
// left out holes.
func tarFile(tw *tar.Writer, f *os.File, h *tar.Header) (sparse bool, err error) {
	size := h.Size
	ranges, next, err := extents(f, 0, size)
	if err != nil {
		return false, err
	}
	if size == 0 || len(ranges) == 1 && ranges[0] == (extent{0, size}) {
		if err := tw.WriteHeader(h); err != nil {
			return false, err
		}
		return false, copyRange(tw, f, extent{0, size})
	}
	for first := true; first || len(ranges) > 0; first = false {
		var rec strings.Builder
		rec.WriteString(strconv.FormatInt(size, 10))
		h.Size = 0
		for _, r := range ranges {
			fmt.Fprintf(&rec, ";%d,%d", r.off, r.len)
			h.Size += r.len
		}
		h.PAXRecords = map[string]string{paxSparse: rec.String()}
		if !first {
			h.PAXRecords[paxContinued] = "1"
		}
		if err := tw.WriteHeader(h); err != nil {
			return true, err
		}
		for _, r := range ranges {
			if err := copyRange(tw, f, r); err != nil {
				return true, err
			}
		}
		if next >= size {
			return true, nil
		}
		if ranges, next, err = extents(f, next, size); err != nil {
			return true, err
		}
	}
	return true, nil
}

// copyRange copies a range of f. If f was truncated meanwhile, by another
// container that shares /dev/shm, zeros take the place of the rest.
func copyRange(w io.Writer, f *os.File, r extent) error {
	n, err := io.Copy(w, io.NewSectionReader(f, r.off, r.len))
	if err != nil {
		return err
	}
	_, err = io.CopyN(w, zeros{}, r.len-n)
	return err
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// parseSparse parses a paxSparse record of an entry with content bytes of
// data. The ranges are in order, do not overlap and lie within the file.
func parseSparse(rec string, content int64) (size int64, ranges []extent, err error) {
	bad := func() (int64, []extent, error) {
		return 0, nil, errors.New("invalid list of the ranges of a sparse file")
	}
	head, rest, _ := strings.Cut(rec, ";")
	size, err = strconv.ParseInt(head, 10, 64)
	if err != nil || size < 0 {
		return bad()
	}
	var end, sum int64
	for rest != "" {
		var item string
		item, rest, _ = strings.Cut(rest, ";")
		a, b, ok := strings.Cut(item, ",")
		off, err1 := strconv.ParseInt(a, 10, 64)
		n, err2 := strconv.ParseInt(b, 10, 64)
		if !ok || err1 != nil || err2 != nil || off < end || off > size || n <= 0 || n > size-off || len(ranges) == maxRanges {
			return bad()
		}
		ranges = append(ranges, extent{off, n})
		end, sum = off+n, sum+n
	}
	if sum != content {
		return bad()
	}
	return size, ranges, nil
}

// untarFile writes the content of an entry to f. The holes of a sparse file
// stay holes.
func untarFile(f *os.File, h *tar.Header, content io.Reader) error {
	rec, ok := h.PAXRecords[paxSparse]
	if !ok {
		_, err := io.Copy(f, content)
		return err
	}
	size, ranges, err := parseSparse(rec, h.Size)
	if err != nil {
		return err
	}
	if err := f.Truncate(size); err != nil {
		return err
	}
	for _, r := range ranges {
		if _, err := io.CopyN(io.NewOffsetWriter(f, r.off), content, r.len); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

// errNoRoom reports an archive that would fill the disk.
var errNoRoom = errors.New("the files the container wrote do not fit on the disk of the images")

// limitedWriter fails with errNoRoom beyond left bytes.
type limitedWriter struct {
	w    io.Writer
	left int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		return 0, errNoRoom
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	return n, err
}

// room returns how much an archive in the file system of f may take: what
// is available, less 5 % of the file system, so that an archive never fills
// the disk of the node.
func room(f *os.File) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &st); err != nil {
		return 0, err
	}
	free := int64(st.Bavail) - int64(st.Blocks/20)
	return max(0, free) * st.Bsize, nil
}
