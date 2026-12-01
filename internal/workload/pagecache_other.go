//go:build !linux

package workload

import (
	"io"
	"os"
)

func residentBytes(string, int64) (int64, error) { return 0, nil }

func warmFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(io.Discard, f)
	return err
}
