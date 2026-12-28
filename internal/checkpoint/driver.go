//go:build linux && cgo

package checkpoint

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>

// The checkpoint API of the CUDA driver (driver 550 and newer), loaded at
// runtime from libcuda.so.1. The argument structs follow cuda.h; every one
// is 64 bytes, with reserved fields that must be zero.
typedef struct { unsigned int timeoutMs; unsigned int reserved0; uint64_t reserved1[7]; } kyb_lock_args;
typedef struct { unsigned char from[16]; unsigned char to[16]; } kyb_gpu_pair;
typedef struct { kyb_gpu_pair *pairs; unsigned int count; char reserved[52]; } kyb_restore_args;

typedef int (*kyb_init_fn)(unsigned int);
typedef int (*kyb_error_fn)(int, const char **);
typedef int (*kyb_state_fn)(int, int *);
typedef int (*kyb_action_fn)(int, void *);

static kyb_init_fn kyb_init;
static kyb_error_fn kyb_error;
static kyb_state_fn kyb_state;
static kyb_action_fn kyb_lock, kyb_checkpoint, kyb_restore, kyb_unlock;

static const char *kyb_load(void) {
	void *lib = dlopen("libcuda.so.1", RTLD_NOW | RTLD_LOCAL);
	if (!lib) return dlerror();
	kyb_init = (kyb_init_fn)dlsym(lib, "cuInit");
	kyb_error = (kyb_error_fn)dlsym(lib, "cuGetErrorString");
	kyb_state = (kyb_state_fn)dlsym(lib, "cuCheckpointProcessGetState");
	kyb_lock = (kyb_action_fn)dlsym(lib, "cuCheckpointProcessLock");
	kyb_checkpoint = (kyb_action_fn)dlsym(lib, "cuCheckpointProcessCheckpoint");
	kyb_restore = (kyb_action_fn)dlsym(lib, "cuCheckpointProcessRestore");
	kyb_unlock = (kyb_action_fn)dlsym(lib, "cuCheckpointProcessUnlock");
	if (!kyb_init || !kyb_state || !kyb_lock || !kyb_checkpoint || !kyb_restore || !kyb_unlock)
		return "libcuda.so.1 has no checkpoint API";
	return NULL;
}

static int kyb_cu_init(void) { return kyb_init(0); }

static const char *kyb_error_string(int rc) {
	const char *s = NULL;
	if (kyb_error) kyb_error(rc, &s);
	return s;
}

static int kyb_get_state(int pid, int *state) { return kyb_state(pid, state); }

static int kyb_lock_process(int pid, unsigned int timeout_ms) {
	kyb_lock_args a;
	memset(&a, 0, sizeof a);
	a.timeoutMs = timeout_ms;
	return kyb_lock(pid, &a);
}

static int kyb_checkpoint_process(int pid) { return kyb_checkpoint(pid, NULL); }

static int kyb_restore_process(int pid, kyb_gpu_pair *pairs, unsigned int count) {
	if (count == 0) return kyb_restore(pid, NULL);
	kyb_restore_args a;
	memset(&a, 0, sizeof a);
	a.pairs = pairs;
	a.count = count;
	return kyb_restore(pid, &a);
}

static int kyb_unlock_process(int pid) { return kyb_unlock(pid, NULL); }
*/
import "C"

import (
	"context"
	"fmt"
	"sync"
	"time"
	"unsafe"
)

// Driver calls the checkpoint API of the CUDA driver directly. Unlike
// cuda-checkpoint, which initialises CUDA again for every step, the driver is
// initialised once, so locking and unlocking take no measurable time.
//
// Calls are serialised: the processes of a job must be handled one after the
// other, and a single resume at a time copies faster than several sharing the
// memory bandwidth.
type Driver struct {
	// LockTimeout is how long a lock waits for running CUDA work.
	LockTimeout time.Duration
	// Timeout bounds every call. The driver call itself cannot be
	// interrupted: one that does not return in time fails with
	// ErrStateUnknown and keeps running. Until it returns, no other call is
	// started; actions fail with ErrBusy and State with ErrStateUnknown.
	Timeout time.Duration

	calls serial
}

var (
	loadOnce sync.Once
	loadErr  error
)

// LoadDriver loads libcuda.so.1 and initialises the CUDA driver. It fails if
// the library is missing or too old for the checkpoint API.
func LoadDriver() (*Driver, error) {
	loadOnce.Do(func() {
		if msg := C.kyb_load(); msg != nil {
			loadErr = fmt.Errorf("loading the CUDA driver: %s", C.GoString(msg))
			return
		}
		if rc := C.kyb_cu_init(); rc != 0 {
			loadErr = fmt.Errorf("initialising the CUDA driver: %w", cudaError(rc))
		}
	})
	if loadErr != nil {
		return nil, loadErr
	}
	return &Driver{}, nil
}

func cudaError(rc C.int) error {
	if s := C.kyb_error_string(rc); s != nil {
		return fmt.Errorf("%s (%d)", C.GoString(s), int(rc))
	}
	return fmt.Errorf("CUDA error %d", int(rc))
}

// call runs a driver call for a process, see serial.do. fn must not use memory
// that is freed when call returns.
func (d *Driver) call(ctx context.Context, pid int, what string, fn func() C.int) error {
	timeout := d.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	return d.calls.do(ctx, timeout, pid, fmt.Sprintf("%s process %d", what, pid), func() error {
		if rc := fn(); rc != 0 {
			return cudaError(rc)
		}
		return nil
	})
}

var driverStates = map[C.int]string{0: StateRunning, 1: StateLocked, 2: StateCheckpointed, 3: StateFailed}

// State returns the CUDA state of a process. It fails for processes that do
// not use CUDA, and with ErrStateUnknown if the driver could not be asked.
func (d *Driver) State(ctx context.Context, pid int) (string, error) {
	st := make(chan C.int, 1)
	if err := d.call(ctx, pid, "reading the state of", func() C.int {
		var v C.int
		rc := C.kyb_get_state(C.int(pid), &v)
		st <- v
		return rc
	}); err != nil {
		return "", stateError(err)
	}
	v := <-st
	if s, ok := driverStates[v]; ok {
		return s, nil
	}
	return "", fmt.Errorf("process %d has the CUDA state %d: %w", pid, int(v), ErrStateUnknown)
}

// Lock blocks further CUDA calls of the process and waits for running work.
func (d *Driver) Lock(ctx context.Context, pid int) error {
	timeout := d.LockTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	return d.call(ctx, pid, "locking", func() C.int {
		return C.kyb_lock_process(C.int(pid), C.uint(timeout.Milliseconds()))
	})
}

// Checkpoint moves the GPU memory of a locked process into host memory.
func (d *Driver) Checkpoint(ctx context.Context, pid int) error {
	return d.call(ctx, pid, "checkpointing", func() C.int {
		return C.kyb_checkpoint_process(C.int(pid))
	})
}

// Restore moves the GPU memory back. deviceMap maps every GPU the process
// was checkpointed on to the GPU it continues on; nil keeps the GPUs.
func (d *Driver) Restore(ctx context.Context, pid int, deviceMap map[string]string) error {
	pairs, err := ParseDeviceMap(deviceMap)
	if err != nil {
		return err
	}
	return d.call(ctx, pid, "restoring", func() C.int {
		if len(pairs) == 0 {
			return C.kyb_restore_process(C.int(pid), nil, 0)
		}
		// Allocated and freed here, not by the caller, who may have given up
		// waiting while the driver still reads the pairs.
		arr := (*C.kyb_gpu_pair)(C.calloc(C.size_t(len(pairs)), C.size_t(unsafe.Sizeof(C.kyb_gpu_pair{}))))
		defer C.free(unsafe.Pointer(arr))
		s := unsafe.Slice(arr, len(pairs))
		for i, p := range pairs {
			for j := range 16 {
				s[i].from[j] = C.uchar(p.From[j])
				s[i].to[j] = C.uchar(p.To[j])
			}
		}
		return C.kyb_restore_process(C.int(pid), arr, C.uint(len(pairs)))
	})
}

// Unlock lets the process continue.
func (d *Driver) Unlock(ctx context.Context, pid int) error {
	return d.call(ctx, pid, "unlocking", func() C.int {
		return C.kyb_unlock_process(C.int(pid))
	})
}
