package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckImagePath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "images")
	image := filepath.Join(root, "ns", "pod", "c")
	if err := os.MkdirAll(image, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkImagePath(image); err == nil {
		t.Fatal("accepted an image directory without the marker")
	}
	if err := os.WriteFile(filepath.Join(root, imageDirMarker), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkImagePath(image); err != nil {
		t.Fatal(err)
	}
	// A link from elsewhere into the image directory resolves to it.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(image, link); err != nil {
		t.Fatal(err)
	}
	if err := checkImagePath(link); err != nil {
		t.Fatal(err)
	}
	// Too shallow or too deep.
	for _, p := range []string{filepath.Join(root, "ns", "pod"), filepath.Join(image, "deeper")} {
		_ = os.MkdirAll(p, 0o700)
		if err := checkImagePath(p); err == nil {
			t.Errorf("accepted %s", p)
		}
	}
	// A directory others may write to.
	if err := os.Chmod(root, 0o777); err != nil {
		t.Fatal(err)
	}
	if err := checkImagePath(image); err == nil {
		t.Fatal("accepted a world-writable image directory")
	}
	// Somewhere else on the host.
	other := filepath.Join(t.TempDir(), "a", "b", "c")
	_ = os.MkdirAll(other, 0o700)
	if err := checkImagePath(other); err == nil {
		t.Fatal("accepted a path outside an image directory")
	}
}
