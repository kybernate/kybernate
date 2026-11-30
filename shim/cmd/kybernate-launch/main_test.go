package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopyJobFile(t *testing.T) {
	src := filepath.Join(t.TempDir(), "job")
	if err := os.WriteFile(src, []byte("job"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	copyDirs = []string{filepath.Join(dir, "missing"), dir}
	dst, err := copyJobFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(dst); err != nil || string(b) != "job" || filepath.Dir(dst) != dir {
		t.Fatalf("copy %s: %q %v", dst, b, err)
	}
}
