//go:build !linux

package workload

import "errors"

// DiskSpace is only implemented on Linux.
func DiskSpace(string) (capacity, available int64, err error) {
	return 0, 0, errors.New("disk space is only measured on Linux")
}
