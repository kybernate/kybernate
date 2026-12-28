package main

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
)

// fakeRunc is the task service of runc that always succeeds, unless an error
// is set.
type fakeRunc struct {
	taskAPI.TTRPCTaskService
	calls    []string
	startErr error
}

func (f *fakeRunc) State(context.Context, *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	return &taskAPI.StateResponse{Pid: 1}, nil
}
func (f *fakeRunc) Checkpoint(context.Context, *taskAPI.CheckpointTaskRequest) (*ptypes.Empty, error) {
	f.calls = append(f.calls, "checkpoint")
	return empty, nil
}
func (f *fakeRunc) Wait(context.Context, *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	return &taskAPI.WaitResponse{}, nil
}
func (f *fakeRunc) Delete(context.Context, *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	f.calls = append(f.calls, "delete")
	return &taskAPI.DeleteResponse{}, nil
}
func (f *fakeRunc) Create(_ context.Context, r *taskAPI.CreateTaskRequest) (*taskAPI.CreateTaskResponse, error) {
	f.calls = append(f.calls, "create from "+filepath.Base(r.Checkpoint))
	return &taskAPI.CreateTaskResponse{}, nil
}
func (f *fakeRunc) Start(context.Context, *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	f.calls = append(f.calls, "start")
	return &taskAPI.StartResponse{Pid: 2}, f.startErr
}

// parkable returns a wrapper with a running container whose rootfs and
// /dev/shm hold a file each.
func parkable(t *testing.T, runc *fakeRunc) (w *wrapper, dir string) {
	t.Helper()
	bundle, upper, shm := t.TempDir(), t.TempDir(), t.TempDir()
	dir = filepath.Join(t.TempDir(), "image")
	write(t, filepath.Join(bundle, "config.json"), `{"mounts":[{"destination":"/dev/shm","type":"bind","source":"`+shm+`"}]}`)
	write(t, filepath.Join(upper, "state.db"), "state")
	write(t, filepath.Join(shm, "sem"), "sem")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	w = newWrapper(&recorder{})
	w.TTRPCTaskService = runc
	w.ctrs["c"] = &ctr{changed: make(chan struct{}), create: &taskAPI.CreateTaskRequest{
		ID: "c", Bundle: bundle, Rootfs: []*types.Mount{{Options: []string{"upperdir=" + upper}}}}}
	return w, dir
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestParkWritesACompleteImage(t *testing.T) {
	w, dir := parkable(t, &fakeRunc{})
	if _, err := w.park(context.Background(), &taskAPI.CheckpointTaskRequest{ID: "c", Path: dir}); err != nil {
		t.Fatal(err)
	}
	if p := w.phaseOf(w.ctrs["c"]); p != parked {
		t.Fatalf("phase %d", p)
	}
	if err := checkImage(dir); err != nil {
		t.Fatal(err)
	}
}

// If the rootfs or /dev/shm cannot be saved (/dev/full stands for a full
// disk), parking fails, the container goes on and the image is refused.
func TestParkFailsWithoutRootfsOrShm(t *testing.T) {
	for _, archive := range []string{rootfsDiff, shmContent} {
		t.Run(archive, func(t *testing.T) {
			runc := &fakeRunc{}
			w, dir := parkable(t, runc)
			if err := os.Symlink("/dev/full", filepath.Join(dir, archive)); err != nil {
				t.Fatal(err)
			}
			if _, err := w.park(context.Background(), &taskAPI.CheckpointTaskRequest{ID: "c", Path: dir}); err == nil {
				t.Fatal("parked without the files of the container")
			}
			if p := w.phaseOf(w.ctrs["c"]); p != running {
				t.Errorf("phase %d, want running", p)
			}
			if got := strings.Join(runc.calls, ", "); got != "checkpoint, delete, create from image, start" {
				t.Errorf("calls %s", got)
			}
			if err := checkImage(dir); err == nil {
				t.Error("the incomplete image is accepted")
			}
		})
	}
}

// If the container cannot be brought back either, it is reported as ended.
func TestParkFailsAndRestoreFails(t *testing.T) {
	w, dir := parkable(t, &fakeRunc{startErr: errors.New("criu failed")})
	if err := os.Symlink("/dev/full", filepath.Join(dir, rootfsDiff)); err != nil {
		t.Fatal(err)
	}
	_, err := w.park(context.Background(), &taskAPI.CheckpointTaskRequest{ID: "c", Path: dir})
	if err == nil || !strings.Contains(err.Error(), "criu failed") || !strings.Contains(err.Error(), "rootfs") {
		t.Fatalf("got %v", err)
	}
	if p := w.phaseOf(w.ctrs["c"]); p != dead {
		t.Fatalf("phase %d, want dead", p)
	}
}

func TestCheckImage(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "f"), strings.Repeat("x", 4096))
	newImage := func(t *testing.T) (string, int64) {
		dir := t.TempDir()
		n, _, err := tarDir(src, filepath.Join(dir, shmContent))
		if err != nil {
			t.Fatal(err)
		}
		return dir, n
	}
	const legacy = `{"gpus":["GPU-1"],"gpuCount":1}`

	t.Run("no description", func(t *testing.T) {
		dir, _ := newImage(t)
		if checkImage(dir) == nil {
			t.Fatal("accepted")
		}
	})
	t.Run("v0.12", func(t *testing.T) {
		dir, n := newImage(t)
		write(t, filepath.Join(dir, metaFile), legacy)
		if err := checkImage(dir); err != nil {
			t.Fatalf("an image of v0.12 is refused: %v", err)
		}
		for _, size := range []int64{n - 1024, 512, 0} {
			if err := os.Truncate(filepath.Join(dir, shmContent), size); err != nil {
				t.Fatal(err)
			}
			if checkImage(dir) == nil {
				t.Errorf("an archive cut off after %d bytes is accepted", size)
			}
		}
	})
	t.Run("v0.12 without archives", func(t *testing.T) {
		dir := t.TempDir()
		write(t, filepath.Join(dir, metaFile), legacy)
		if err := checkImage(dir); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("listed", func(t *testing.T) {
		dir, n := newImage(t)
		spec, _ := readSpec(bundleWith(t, `{}`))
		if err := writeMeta(spec, dir, map[string]int64{shmContent: n}, false); err != nil {
			t.Fatal(err)
		}
		if err := checkImage(dir); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(filepath.Join(dir, shmContent), n-1); err != nil {
			t.Fatal(err)
		}
		if checkImage(dir) == nil {
			t.Error("a cut off archive is accepted")
		}
		if err := os.Remove(filepath.Join(dir, shmContent)); err != nil {
			t.Fatal(err)
		}
		if checkImage(dir) == nil {
			t.Error("a missing archive is accepted")
		}
	})
}

func bundleWith(t *testing.T, spec string) string {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "config.json"), spec)
	return dir
}

// An archive of a shim up to v0.12 is restored as before.
func TestUntarReadsPlainArchives(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "x.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	content := "a" + strings.Repeat("\x00", 1<<20) + "b"
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "f", Mode: 0o600, Size: int64(len(content)), Uid: os.Getuid(), Gid: os.Getgid()}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(content)); err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(tw.Close(), f.Close()); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	if err := untarIfPresent(archive, dst); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "f")); err != nil || string(b) != content {
		t.Fatalf("content differs: %v", err)
	}
}

// The node agent asks for a restore again after it restarted: it waits for
// one that still runs and does nothing for a container that is back.
func TestRestoreIsAskedForTwice(t *testing.T) {
	runc := &slowRunc{fakeRunc: &fakeRunc{}, started: make(chan struct{}), proceed: make(chan struct{})}
	w, dir := parkable(t, runc.fakeRunc)
	w.TTRPCTaskService = runc
	ctx := context.Background()
	if _, err := w.park(ctx, &taskAPI.CheckpointTaskRequest{ID: "c", Path: dir}); err != nil {
		t.Fatal(err)
	}
	first, second := make(chan error, 1), make(chan error, 1)
	go func() { _, err := w.restore(ctx, "c"); first <- err }()
	<-runc.started
	go func() { _, err := w.restore(ctx, "c"); second <- err }()
	select {
	case err := <-second:
		t.Fatalf("did not wait for the first restore: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := w.restore(short, "c"); err == nil {
		t.Fatal("a restore still under way was reported as done")
	}
	close(runc.proceed)
	if err := errors.Join(<-first, <-second); err != nil {
		t.Fatal(err)
	}
	if _, err := w.restore(ctx, "c"); err != nil {
		t.Fatalf("a running container: %v", err)
	}
	if got := strings.Join(runc.calls, ", "); got != "checkpoint, delete, create from image, start" {
		t.Fatalf("calls %s", got)
	}
}

// slowRunc holds the start of a container until proceed is closed.
type slowRunc struct {
	*fakeRunc
	started, proceed chan struct{}
}

func (s *slowRunc) Start(ctx context.Context, r *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	close(s.started)
	<-s.proceed
	return s.fakeRunc.Start(ctx, r)
}
