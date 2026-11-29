package checkpoint

import (
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
)

// StateFailed is reported by the driver for a process whose checkpoint or
// restore failed.
const StateFailed = "failed"

// GPUPair maps the GPU a process was checkpointed on to the GPU it continues
// on, as raw UUIDs.
type GPUPair struct {
	From, To [16]byte
}

// ParseDeviceMap turns a device map of GPU UUIDs ("GPU-xxxxxxxx-...") into
// pairs, sorted by the old UUID.
func ParseDeviceMap(m map[string]string) ([]GPUPair, error) {
	froms := make([]string, 0, len(m))
	for from := range m {
		froms = append(froms, from)
	}
	slices.Sort(froms)
	pairs := make([]GPUPair, 0, len(m))
	for _, from := range froms {
		f, err := ParseUUID(from)
		if err != nil {
			return nil, err
		}
		t, err := ParseUUID(m[from])
		if err != nil {
			return nil, err
		}
		pairs = append(pairs, GPUPair{From: f, To: t})
	}
	return pairs, nil
}

// ParseUUID parses a GPU UUID as NVML and nvidia-smi print it.
func ParseUUID(s string) ([16]byte, error) {
	var u [16]byte
	h := strings.ReplaceAll(strings.TrimPrefix(s, "GPU-"), "-", "")
	if len(h) != 32 {
		return u, fmt.Errorf("invalid GPU UUID %q", s)
	}
	if _, err := hex.Decode(u[:], []byte(h)); err != nil {
		return u, fmt.Errorf("invalid GPU UUID %q: %w", s, err)
	}
	return u, nil
}
