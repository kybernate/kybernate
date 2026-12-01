package workload

import (
	"bufio"
	"os"
	"strconv"
	"strings"
)

// DefaultMemInfo is where the kernel reports the host memory.
const DefaultMemInfo = "/proc/meminfo"

// HostMemory reads MemTotal and MemAvailable in bytes from a meminfo file
// such as /proc/meminfo.
func HostMemory(path string) (total, available int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = f.Close() }()
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) < 2 {
			continue
		}
		kb, err := strconv.ParseInt(fields[1], 10, 64)
		if err != nil {
			continue
		}
		switch fields[0] {
		case "MemTotal:":
			total = kb * 1024
		case "MemAvailable:":
			available = kb * 1024
		}
	}
	return total, available, s.Err()
}

// space fills in the host memory and the space of the image directory's
// file system. Errors leave the fields empty.
func (m *Manager) space(u *tierSpace) {
	path := m.MemInfo
	if path == "" {
		path = DefaultMemInfo
	}
	u.ramTotal, u.ramAvailable, _ = HostMemory(path)
	if m.ImageDir != "" {
		u.diskCapacity, u.diskAvailable, _ = DiskSpace(m.ImageDir)
	}
}

type tierSpace struct {
	ramTotal, ramAvailable, diskCapacity, diskAvailable int64
}
