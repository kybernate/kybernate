package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTarRoundTrip(t *testing.T) {
	src, dst, dir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "a/b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "a/b/f"), []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b/f", filepath.Join(src, "a/l")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	if err := untarIfPresent(archive, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "a/b/f")); err != nil || string(b) != "data" {
		t.Fatalf("file: %q %v", b, err)
	}
	if l, err := os.Readlink(filepath.Join(dst, "a/l")); err != nil || l != "b/f" {
		t.Fatalf("symlink: %q %v", l, err)
	}
	if err := untarIfPresent(filepath.Join(dir, "missing.tar"), dst); err != nil {
		t.Fatalf("a missing archive is no error: %v", err)
	}
}

// An absolute symlink in the target tree must not lead out of it.
func TestUntarStaysInsideRoot(t *testing.T) {
	src, root, outside, dir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run/x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "run")); err != nil { // like /var/run -> /run
		t.Fatal(err)
	}
	if err := untarIfPresent(archive, root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(outside, "x")); err == nil {
		t.Fatal("the file was written outside the root")
	}
}
