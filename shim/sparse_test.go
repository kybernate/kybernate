package main

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func allocated(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Blocks * 512
}

// sparseFile writes 4 KiB with its number at each of the offsets.
func sparseFile(t *testing.T, path string, size int64, offsets ...int64) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	for i, off := range offsets {
		b := make([]byte, 4096)
		copy(b, fmt.Sprintf("block %d", i))
		if _, err := f.WriteAt(b, off); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestSparseFilesStaySparse(t *testing.T) {
	const gib = 1 << 30
	src, dst, dir := t.TempDir(), t.TempDir(), t.TempDir()
	many := make([]int64, 2*maxRanges+500) // three entries
	for i := range many {
		many[i] = int64(i) << 20
	}
	files := map[string][]int64{
		"empty":  nil,
		"middle": {5 * gib},
		"ends":   {0, 100*gib - 4096},
		"many":   many,
	}
	for name, offsets := range files {
		sparseFile(t, filepath.Join(src, name), 100*gib, offsets...)
	}
	sparseFile(t, filepath.Join(src, "dense"), 4096, 0)
	if allocated(t, filepath.Join(src, "empty")) != 0 {
		t.Skip("the file system has no sparse files")
	}
	archive := filepath.Join(dir, "x.tar")
	size, sparse, err := tarDir(src, archive)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(archive); !sparse || fi.Size() != size || size > 256<<20 {
		t.Fatalf("archive of %d bytes, reported %d, sparse %v", fi.Size(), size, sparse)
	}
	if err := untarIfPresent(archive, dst); err != nil {
		t.Fatal(err)
	}
	for name, offsets := range files {
		p := filepath.Join(dst, name)
		fi, err := os.Stat(p)
		if err != nil || fi.Size() != 100*gib {
			t.Fatalf("%s: %v %v", name, fi, err)
		}
		if n, want := allocated(t, p), allocated(t, filepath.Join(src, name)); n > 2*want+(1<<20) {
			t.Errorf("%s takes %d bytes, the original %d", name, n, want)
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 4096)
		for i, off := range offsets {
			want := fmt.Sprintf("block %d", i)
			if _, err := f.ReadAt(b, off); err != nil && err != io.EOF || string(b[:len(want)]) != want || b[len(want)] != 0 {
				t.Fatalf("%s at %d: %q, want %q, %v", name, off, b[:16], want, err)
			}
		}
		_ = f.Close()
	}
	if b, err := os.ReadFile(filepath.Join(dst, "dense")); err != nil || len(b) != 4096 {
		t.Fatalf("dense: %d bytes, %v", len(b), err)
	}
}

// An image with sparse archives must not look complete to shims up to v0.12,
// which look for metaFile and would restore them with the wrong content.
func TestSparseImageIsHiddenFromOldShims(t *testing.T) {
	dir := t.TempDir()
	spec, err := readSpec(bundleWith(t, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if err := writeMeta(spec, dir, map[string]int64{}, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, metaFile)); !os.IsNotExist(err) {
		t.Fatalf("%s is there: %v", metaFile, err)
	}
	if err := checkImage(dir); err != nil {
		t.Fatal(err)
	}
}

func TestParseSparseRefusesInvalidRanges(t *testing.T) {
	if size, r, err := parseSparse("100;0,10;50,50", 60); err != nil || size != 100 || len(r) != 2 {
		t.Fatalf("%d %v %v", size, r, err)
	}
	if size, r, err := parseSparse("100", 0); err != nil || size != 100 || len(r) != 0 {
		t.Fatalf("%d %v %v", size, r, err)
	}
	for _, c := range []struct {
		rec     string
		content int64
	}{
		{"", 0}, {"-1", 0}, {"100;0,10", 20}, {"100;90,20", 20}, {"100;-1,5", 5}, {"100;50,10;0,10", 20},
		{"100;0,10;5,10", 20}, {"100;0,0", 0}, {"100;5", 5}, {"100;9223372036854775807,1", 1},
		{"100;50,9223372036854775807", 5}, {"100;0,10;", 11},
	} {
		if _, _, err := parseSparse(c.rec, c.content); err == nil {
			t.Errorf("accepted %q with %d bytes", c.rec, c.content)
		}
	}
}

func TestArchiveIsLimited(t *testing.T) {
	w := &limitedWriter{w: io.Discard, left: 2048}
	tw := tar.NewWriter(w)
	if err := tw.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeReg, Size: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(make([]byte, 1<<20)); !errors.Is(err, errNoRoom) {
		t.Fatalf("got %v", err)
	}
	f, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if n, err := room(f); err != nil || n <= 0 {
		t.Fatalf("room %d %v", n, err)
	}
}

// A file that shrinks while it is archived is filled up with zeros.
func TestCopyRangeOfAShrunkFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.WriteString("abc"); err != nil {
		t.Fatal(err)
	}
	w := &limitedWriter{w: io.Discard, left: 100}
	if err := copyRange(w, f, extent{1, 50}); err != nil || w.left != 50 {
		t.Fatalf("%v, %d left", err, w.left)
	}
}
