package checkpoint

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrStateUnknown reports that nobody can tell in which state a process is:
// a call was started but did not return in time and may still take effect,
// or the state could not be read. Until State answers again, the process
// must be treated as one that uses its GPUs.
//
// An action that fails without it has ended, so State tells what it left.
var ErrStateUnknown = errors.New("the CUDA state of the process is unknown")

// ErrBusy reports an action that was never started, because an earlier call
// of the driver has not returned. The action changed nothing.
var ErrBusy = errors.New("an earlier call of the CUDA driver has not returned")

// serial runs calls that cannot be interrupted, one at a time.
type serial struct {
	mu   sync.Mutex
	slot chan struct{}
	// late is the process of a call that outlived its timeout and still
	// runs, 0 if there is none.
	late int
}

func (s *serial) lateCall() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.late
}

// do waits up to timeout for its turn, then runs fn and waits up to timeout
// for it. If fn does not return in time, do returns ErrStateUnknown while fn
// keeps running: everything fn uses must belong to fn alone. A call that did
// not get its turn is never run and returns ErrBusy, or ErrStateUnknown if
// the call in its way is one for the same process.
func (s *serial) do(ctx context.Context, timeout time.Duration, pid int, what string, fn func() error) error {
	s.mu.Lock()
	if s.slot == nil {
		s.slot = make(chan struct{}, 1)
	}
	slot := s.slot
	s.mu.Unlock()

	notRun := func(cause error) error {
		if s.lateCall() == pid {
			return fmt.Errorf("%s: %w: %w", what, cause, ErrStateUnknown)
		}
		return fmt.Errorf("%s: %w", what, cause)
	}
	if err := ctx.Err(); err != nil {
		return notRun(err)
	}
	select {
	case slot <- struct{}{}:
	default:
		if s.lateCall() != 0 {
			return notRun(ErrBusy)
		}
		t := time.NewTimer(timeout)
		defer t.Stop()
		select {
		case slot <- struct{}{}:
		case <-ctx.Done():
			return notRun(ctx.Err())
		case <-t.C:
			return notRun(ErrBusy)
		}
	}

	done := make(chan error, 1)
	finished := false // guarded by s.mu
	go func() {
		err := fn()
		s.mu.Lock()
		finished, s.late = true, 0
		s.mu.Unlock()
		done <- err
		<-slot
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	var cause error
	select {
	case err := <-done:
		return wrap(what, err)
	case <-ctx.Done():
		cause = ctx.Err()
	case <-t.C:
		cause = fmt.Errorf("did not finish within %s", timeout)
	}
	s.mu.Lock()
	if finished {
		s.mu.Unlock()
		return wrap(what, <-done)
	}
	s.late = pid
	s.mu.Unlock()
	return fmt.Errorf("%s: %w: %w", what, cause, ErrStateUnknown)
}

func wrap(what string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", what, err)
}

// stateError turns an error of a call that asks for a state into the error of
// State: if the call did not run to its end, the state is unknown.
func stateError(err error) error {
	if errors.Is(err, ErrStateUnknown) {
		return err
	}
	if errors.Is(err, ErrBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", err, ErrStateUnknown)
	}
	return err
}
