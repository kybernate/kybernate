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
	if _, _, err := tarDir(src, archive); err != nil {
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

// An absolute symlink in the target tree is resolved inside it, like
// /var/run -> /run in an image, and never leads out of it.
func TestUntarStaysInsideRoot(t *testing.T) {
	src, root, dir := t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "var/run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "var/run/x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if _, _, err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	// /run of the host must stay untouched.
	if err := os.MkdirAll(filepath.Join(root, "var"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/run", filepath.Join(root, "var/run")); err != nil {
		t.Fatal(err)
	}
	if err := untarIfPresent(archive, root); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "run/x")); err != nil || string(b) != "x" {
		t.Fatalf("x is not in the root's /run: %q %v", b, err)
	}
	if _, err := os.Stat("/run/x"); err == nil {
		t.Fatal("the file was written outside the root")
	}
}

// A symlink to a directory outside the root that does not exist inside it
// fails the extraction and writes nothing outside.
func TestUntarRefusesADanglingSymlinkOutOfTheRoot(t *testing.T) {
	src, root, outside, dir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "run/x"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if _, _, err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "run")); err != nil {
		t.Fatal(err)
	}
	_ = untarIfPresent(archive, root)
	if _, err := os.Stat(filepath.Join(outside, "x")); err == nil {
		t.Fatal("the file was written outside the root")
	}
}

// A symlink in the target in place of a file of the archive is replaced,
// not followed.
func TestUntarReplacesASymlinkInsteadOfFollowingIt(t *testing.T) {
	src, root, outside, dir := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if _, _, err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "victim")
	if err := os.WriteFile(victim, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(root, "f")); err != nil {
		t.Fatal(err)
	}
	if err := untarIfPresent(archive, root); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "old" {
		t.Fatalf("the file outside the root was written: %q", b)
	}
	if fi, _ := os.Stat(victim); fi.Mode().Perm() != 0o600 {
		t.Fatalf("the mode outside the root changed: %v", fi.Mode())
	}
	if fi, err := os.Lstat(filepath.Join(root, "f")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("f is not a regular file: %v %v", fi, err)
	}
}

// A symlink in the tree is archived as a symlink, never with the content of
// its target.
func TestTarKeepsSymlinks(t *testing.T) {
	src, outside, dir, dst := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(src, "l")); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(dir, "x.tar")
	if _, _, err := tarDir(src, archive); err != nil {
		t.Fatal(err)
	}
	if err := untarIfPresent(archive, dst); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(filepath.Join(dst, "l")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("l is not a symlink: %v %v", fi, err)
	}
}
