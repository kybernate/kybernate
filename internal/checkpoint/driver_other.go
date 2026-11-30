//go:build !linux || !cgo

package checkpoint

import (
	"context"
	"errors"
	"time"
)

// Driver calls the checkpoint API of the CUDA driver. It needs Linux and cgo.
type Driver struct {
	LockTimeout time.Duration
	Timeout     time.Duration
}

var errNoDriver = errors.New("the CUDA driver API needs Linux and cgo")

// LoadDriver always fails on this platform.
func LoadDriver() (*Driver, error) { return nil, errNoDriver }

func (*Driver) State(context.Context, int) (string, error)            { return "", errNoDriver }
func (*Driver) Lock(context.Context, int) error                       { return errNoDriver }
func (*Driver) Checkpoint(context.Context, int) error                 { return errNoDriver }
func (*Driver) Restore(context.Context, int, map[string]string) error { return errNoDriver }
func (*Driver) Unlock(context.Context, int) error                     { return errNoDriver }
