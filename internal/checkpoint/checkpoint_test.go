package checkpoint

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeProc(t *testing.T, root string, pid, cgroup string) {
	t.Helper()
	dir := filepath.Join(root, pid)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestContainerPIDs(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, "10", "0::/kubepods.slice/kubepods-besteffort-podx.slice/cri-containerd-abc123.scope\n")
	writeProc(t, root, "11", "0::/kubepods.slice/kubepods-besteffort-podx.slice/cri-containerd-abc123.scope\n")
	writeProc(t, root, "12", "0::/kubepods.slice/kubepods-besteffort-podx.slice/cri-containerd-other.scope\n")
	writeProc(t, root, "self", "0::/\n")
	pids, err := Procfs{Root: root}.ContainerPIDs("abc123")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(pids, []int{10, 11}) {
		t.Fatalf("pids = %v", pids)
	}
	if _, err := (Procfs{Root: root}).ContainerPIDs(""); err == nil {
		t.Fatal("an empty container ID matched")
	}
}

// fakeRun records calls and answers --get-state for the PIDs in cuda.
type fakeRun struct {
	calls []string
	cuda  map[string]string
}

func (f *fakeRun) run(_ context.Context, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if args[0] == "--get-state" {
		if st, ok := f.cuda[args[2]]; ok {
			return []byte(st + "\n"), nil
		}
		return []byte(`Error getting process state: "OS call failed"`), errors.New("exit status 1")
	}
	return nil, nil
}

func TestCUDAProcessesAndActions(t *testing.T) {
	root := t.TempDir()
	writeProc(t, root, "20", "0::/cri-containerd-c1.scope\n") // shell, no CUDA
	writeProc(t, root, "21", "0::/cri-containerd-c1.scope\n") // CUDA
	f := &fakeRun{cuda: map[string]string{"21": "running"}}
	tool := Tool{Path: "/usr/local/bin/cuda-checkpoint", Run: f.run}

	procs, err := CUDAProcesses(context.Background(), tool, Procfs{Root: root}, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if len(procs) != 1 || procs[0].PID != 21 || procs[0].State != StateRunning {
		t.Fatalf("processes = %+v", procs)
	}

	ctx := context.Background()
	_ = tool.Lock(ctx, 21)
	_ = tool.Checkpoint(ctx, 21)
	_ = tool.Restore(ctx, 21, map[string]string{"GPU-b": "GPU-a", "GPU-a": "GPU-b"})
	_ = tool.Unlock(ctx, 21)
	want := []string{
		"/usr/local/bin/cuda-checkpoint --action lock --pid 21 --timeout 30000",
		"/usr/local/bin/cuda-checkpoint --action checkpoint --pid 21",
		"/usr/local/bin/cuda-checkpoint --action restore --pid 21 --device-map GPU-a=GPU-b,GPU-b=GPU-a",
		"/usr/local/bin/cuda-checkpoint --action unlock --pid 21",
	}
	if got := f.calls[len(f.calls)-4:]; !slices.Equal(got, want) {
		t.Fatalf("calls:\n%s", strings.Join(got, "\n"))
	}

	if _, err := CUDAProcesses(ctx, tool, Procfs{Root: root}, "none"); err == nil {
		t.Fatal("a container without processes returned CUDA processes")
	}
}

func TestActionsTimeOut(t *testing.T) {
	tool := Tool{Timeout: 20 * time.Millisecond, Run: func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	err := tool.Checkpoint(context.Background(), 7)
	if err == nil || !strings.Contains(err.Error(), "checkpoint did not finish within 20ms") {
		t.Fatalf("err = %v", err)
	}
}

func TestProcfsEnviron(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "42"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "42", "environ"), []byte("A=1\x00CUDA_CHECKPOINT_JOB_FILE=/proc/1/fd/3\x00EMPTY=\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	env, err := Procfs{Root: root}.Environ(42)
	if err != nil {
		t.Fatal(err)
	}
	if env["A"] != "1" || env["CUDA_CHECKPOINT_JOB_FILE"] != "/proc/1/fd/3" || len(env) != 3 {
		t.Fatalf("env = %v", env)
	}
	if _, err := (Procfs{Root: root}).Environ(43); err == nil {
		t.Fatal("missing process: no error")
	}
}

func TestProcfsJobAndMemory(t *testing.T) {
	root := t.TempDir()
	fd := filepath.Join(root, "7", "fd")
	if err := os.MkdirAll(fd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/memfd:cudacheckpointjobfile (deleted)", filepath.Join(fd, "10")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/null", filepath.Join(fd, "0")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "7", "status"), []byte("Name:\tpython\nVmRSS:\t   2144 kB\nRssAnon:\t   2048 kB\nRssFile:\t     64 kB\nRssShmem:\t     32 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := Procfs{Root: root}
	if in, err := p.InCheckpointJob(7); err != nil || !in {
		t.Fatalf("job member: %v %v", in, err)
	}
	if err := os.Remove(filepath.Join(fd, "10")); err != nil {
		t.Fatal(err)
	}
	if in, _ := p.InCheckpointJob(7); in {
		t.Fatal("not a job member any more")
	}
	// A process that only has the copy of kybernate-launch open.
	if err := os.Symlink("/dev/shm/.kybernate-cuda-job", filepath.Join(fd, "11")); err != nil {
		t.Fatal(err)
	}
	if in, err := p.InCheckpointJob(7); err != nil || !in {
		t.Fatalf("job member through the copy: %v %v", in, err)
	}
	if own, shared, err := p.ResidentBytes(7); err != nil || own != 2048<<10 || shared != 96<<10 {
		t.Fatalf("rss = %d, shared %d, %v", own, shared, err)
	}
}

func TestExternalConnections(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "42", "net")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tcp := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:1F40 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0000000000000000 100 0 0 10 0
   1: 0500000A:1F40 0100000A:A112 01 00000000:00000000 00:00000000 00000000     0        0 2 1 0000000000000000 20 4 30 10 -1
   2: 0100007F:A76A 0100007F:AAE7 01 00000000:00000000 00:00000000 00000000     0        0 3 1 0000000000000000 20 4 30 10 -1
`
	tcp6 := `  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000001000000:1F40 00000000000000000000000001000000:9C40 01 00000000:00000000 00:00000000 00000000     0        0 4 1 0000000000000000 20 4 30 10 -1
`
	if err := os.WriteFile(filepath.Join(dir, "tcp"), []byte(tcp), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tcp6"), []byte(tcp6), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Procfs{Root: root}.ExternalConnections(42)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "10.0.0.1:41234" {
		t.Fatalf("connections %v, want only 10.0.0.1:41234", got)
	}
}
