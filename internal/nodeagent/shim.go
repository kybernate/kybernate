package nodeagent

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// shimPath and launcherPath are where the image carries Kybernate's
// containerd shim and kybernate-launch.
const (
	shimPath     = "/usr/local/bin/containerd-shim-kybernate-v2"
	launcherPath = "/usr/local/bin/kybernate-launch"
)

// copyShim installs the shim into dir atomically: running shims keep the old
// file, new containers start the new one.
// versionedName is the file name of a binary with the start of its SHA-256.
func versionedName(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%x", filepath.Base(path), h.Sum(nil)[:6]), nil
}

// hostLauncherPath is the versioned file of kybernate-launch on the host
// that matches the agent's image, or the given path if it cannot tell.
func hostLauncherPath(host string) string {
	if host == "" {
		return ""
	}
	name, err := versionedName(launcherPath)
	if err != nil {
		return host
	}
	return filepath.Join(filepath.Dir(host), name)
}

func copyShim(src, dir, name string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp, err := os.CreateTemp(dir, ".containerd-shim-kybernate-v2-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}

// InstallShim copies Kybernate's containerd shim and kybernate-launch from the
// image into dir.
func InstallShim(dir string) error {
	if err := copyShim(shimPath, dir, filepath.Base(shimPath)); err != nil {
		return fmt.Errorf("installing the shim: %w", err)
	}
	fmt.Println("installed", filepath.Join(dir, filepath.Base(shimPath)))
	// Containers mount kybernate-launch from the host, and images of
	// them refer to that file. Each version gets a file of its own that
	// is never replaced, so that an upgrade leaves the images intact.
	name, err := versionedName(launcherPath)
	if err == nil {
		if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
			err = copyShim(launcherPath, dir, name)
		}
	}
	if err == nil {
		err = copyShim(launcherPath, dir, filepath.Base(launcherPath))
	}
	if err != nil {
		return fmt.Errorf("installing kybernate-launch: %w", err)
	}
	fmt.Println("installed", filepath.Join(dir, name))
	return nil
}
