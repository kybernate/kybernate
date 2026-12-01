//go:build linux

package workload

import "golang.org/x/sys/unix"

// DiskSpace reports the size and the free space, for unprivileged users, of
// the file system that holds path.
func DiskSpace(path string) (capacity, available int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Blocks) * st.Bsize, int64(st.Bavail) * st.Bsize, nil
}
