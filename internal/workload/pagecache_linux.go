package workload

import (
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// residentBytes is the part of a file in the page cache, from mincore.
func residentBytes(path string, size int64) (int64, error) {
	if size == 0 {
		return 0, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	data, err := unix.Mmap(int(f.Fd()), 0, int(size), unix.PROT_READ, unix.MAP_SHARED)
	if err != nil {
		return 0, err
	}
	defer func() { _ = unix.Munmap(data) }()
	page := int64(os.Getpagesize())
	vec := make([]byte, (size+page-1)/page)
	// #nosec G103 -- mincore has no wrapper in x/sys.
	if _, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&vec[0]))); errno != 0 {
		return 0, errno
	}
	var n int64
	for i, v := range vec {
		if v&1 == 0 {
			continue
		}
		if int64(i) == int64(len(vec))-1 {
			n += size - int64(i)*page
		} else {
			n += page
		}
	}
	return n, nil
}

// warmFile reads a file sequentially, which puts it into the page cache.
func warmFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_SEQUENTIAL)
	buf := make([]byte, 4<<20)
	for {
		if _, err := f.Read(buf); err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
