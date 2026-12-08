package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// imageDirMarker is the file the node agent puts into its image directory.
// The shim restores only images below a directory with it, so that a path
// in a container's annotations cannot point it at other files of the host.
// The name must match workload.ImageDirMarker.
const imageDirMarker = ".kybernate-images"

// checkImagePath accepts an image path of the form
// <image directory>/<namespace>/<pod>/<container> whose image directory
// carries the marker. Directory and marker must belong to the user the shim
// runs as and must not be writable by others.
func checkImagePath(path string) error {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return err
	}
	if !filepath.IsAbs(resolved) {
		return fmt.Errorf("%s is not an absolute path", path)
	}
	root := filepath.Dir(filepath.Dir(filepath.Dir(resolved)))
	rel, err := filepath.Rel(root, resolved)
	if err != nil || strings.Count(rel, string(filepath.Separator)) != 2 || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("%s is not an image of a Kybernate image directory", path)
	}
	for _, p := range []string{root, filepath.Join(root, imageDirMarker)} {
		fi, err := os.Lstat(p)
		if err != nil {
			return fmt.Errorf("%s is not in a Kybernate image directory: %w", path, err)
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0o022 != 0 || fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s must belong to the shim's user and be writable only by it", p)
		}
	}
	return nil
}
