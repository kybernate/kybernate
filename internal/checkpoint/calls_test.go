package checkpoint

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// A call that outlives its timeout leaves the state unknown, blocks later
// calls without queueing them, and frees the way when it returns.
func TestSerialLateCall(t *testing.T) {
	var s serial
	ctx := context.Background()
	hang := make(chan struct{})
	err := s.do(ctx, 20*time.Millisecond, 1, "restoring", func() error { <-hang; return nil })
	if !errors.Is(err, ErrStateUnknown) {
		t.Fatalf("late call: %v", err)
	}

	ran := make(chan int, 2)
	err = s.do(ctx, time.Hour, 2, "locking", func() error { ran <- 2; return nil })
	if !errors.Is(err, ErrBusy) || errors.Is(err, ErrStateUnknown) {
		t.Fatalf("another process: %v, want only ErrBusy", err)
	}
	if err := stateError(err); !errors.Is(err, ErrStateUnknown) {
		t.Fatalf("a state that could not be asked: %v", err)
	}
	err = s.do(ctx, time.Hour, 1, "unlocking", func() error { ran <- 1; return nil })
	if !errors.Is(err, ErrBusy) || !errors.Is(err, ErrStateUnknown) {
		t.Fatalf("the same process: %v, want ErrBusy and ErrStateUnknown", err)
	}

	close(hang)
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := s.do(ctx, time.Second, 1, "state", func() error { return nil })
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still blocked after the late call returned: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
	if len(ran) != 0 {
		t.Fatal("a call reported as failed ran later")
	}
}

// A call that gives up waiting for its turn is never run.
func TestSerialGivesUpItsTurn(t *testing.T) {
	var s serial
	started, hang := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- s.do(context.Background(), time.Minute, 1, "checkpointing", func() error { close(started); <-hang; return nil })
	}()
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	ran := false
	err := s.do(ctx, time.Minute, 2, "locking", func() error { ran = true; return nil })
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStateUnknown) {
		t.Fatalf("waiting call: %v", err)
	}
	close(hang)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := s.do(context.Background(), time.Minute, 3, "x", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if ran {
		t.Fatal("the call ran after it was reported as failed")
	}
}

func TestSerialPassesErrors(t *testing.T) {
	var s serial
	fail := errors.New("out of memory (2)")
	err := s.do(context.Background(), time.Minute, 7, "restoring process 7", func() error { return fail })
	if !errors.Is(err, fail) || errors.Is(err, ErrStateUnknown) {
		t.Fatalf("got %v", err)
	}
}

func TestToolStateUnknown(t *testing.T) {
	ctx := context.Background()
	hang := Tool{Timeout: 10 * time.Millisecond, Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	if _, err := hang.State(ctx, 1); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("state: %v", err)
	}
	if err := hang.Restore(ctx, 1, nil); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("restore: %v", err)
	}
	if _, err := (Tool{Path: filepath.Join(t.TempDir(), "missing")}).State(ctx, 1); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("a missing binary: %v", err)
	}
	if _, err := (Tool{Path: "kybernate-no-such-tool"}).State(ctx, 1); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("a missing binary in the PATH: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := hang.State(cancelled, 1); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("cancelled: %v", err)
	}
	// The tool ran and said no: the process does not use CUDA.
	no := Tool{Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		out, err := exec.CommandContext(ctx, "sh", "-c", "echo not a CUDA process; exit 1").CombinedOutput()
		return out, err
	}}
	if _, err := no.State(ctx, 1); err == nil || errors.Is(err, ErrStateUnknown) {
		t.Errorf("no CUDA process: %v", err)
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "5"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "5", "cgroup"), []byte("0::/c1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := CUDAProcesses(ctx, hang, Procfs{Root: root}, "c1"); !errors.Is(err, ErrStateUnknown) {
		t.Errorf("CUDAProcesses skipped a process of unknown state: %v", err)
	}
}

// A container with very many sockets costs the agent little memory.
func TestExternalConnectionsAreBounded(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "9", "net")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const header = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"
	loop := strings.Repeat("   0: 0100007F:1F90 0100007F:C350 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 20 4 30 10 -1\n", 50000)
	ext := strings.Repeat("   0: 0100000A:1F90 0200000A:C350 01 00000000:00000000 00:00000000 00000000     0        0 1 1 0 20 4 30 10 -1\n", 100)
	if err := os.WriteFile(filepath.Join(dir, "tcp"), []byte(header+loop+ext), 0o600); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	got, err := Procfs{Root: root}.ExternalConnections(9)
	if err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if len(got) != maxConnections || got[0] != "10.0.0.2:50000" {
		t.Fatalf("got %d connections: %v", len(got), got)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 8<<20 {
		t.Errorf("allocated %d MiB", n>>20)
	}
}
