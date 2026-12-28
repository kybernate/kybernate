package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/containerd/cgroups/v3/cgroup2/stats"
	eventstypes "github.com/containerd/containerd/api/events"
	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/containerd/api/types/task"
	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/protobuf"
	ptypes "github.com/containerd/containerd/v2/pkg/protobuf/types"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/containerd/log"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	specs "github.com/opencontainers/runtime-spec/specs-go"
	"google.golang.org/protobuf/proto"
)

const (
	annRestoreFrom = "kybernate.io/restore-from"
	annAction      = "kybernate.io/action"
	rootfsDiff     = "kybernate-rootfs.tar"
	shmContent     = "kybernate-shm.tar"
)

type phase int

const (
	running   phase = iota
	parking         // runc checkpoint is writing the container to disk
	parked          // on disk, no processes, containerd still sees it running
	restoring       // runc restore is bringing it back
	dead            // killed while parked, or the restore failed
)

func (p phase) hidden() bool { return p == parking || p == parked || p == restoring }

type ctr struct {
	create   *taskAPI.CreateTaskRequest
	restored bool // created from a checkpoint of another container
	phase    phase
	gen      int // counts restores, so Wait can tell a park from a real exit
	pid      uint32
	image    string
	holds    []*os.File
	changed  chan struct{}
	exit     uint32
	exitedAt time.Time
}

// set changes the phase and wakes everyone waiting for a change. Callers hold w.mu.
func (c *ctr) set(p phase) {
	c.phase = p
	close(c.changed)
	c.changed = make(chan struct{})
}

type wrapper struct {
	taskAPI.TTRPCTaskService
	pub *filterPublisher

	mu   sync.Mutex
	ctrs map[string]*ctr
}

func newWrapper(p shim.Publisher) *wrapper {
	return &wrapper{
		pub:  &filterPublisher{Publisher: p, skip: map[string]int{}},
		ctrs: map[string]*ctr{},
	}
}

func (w *wrapper) RegisterTTRPC(s *ttrpc.Server) error {
	taskAPI.RegisterTTRPCTaskService(s, w)
	return nil
}

func (w *wrapper) get(id string) *ctr {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.ctrs[id]
}

var empty = &ptypes.Empty{}

func busy(id string) error {
	return errgrpc.ToGRPCf(errdefs.ErrUnavailable, "container %s is moving to or from disk", id)
}

// Create starts a container with runc restore when its spec names a checkpoint.
func (w *wrapper) Create(ctx context.Context, r *taskAPI.CreateTaskRequest) (*taskAPI.CreateTaskResponse, error) {
	if err := pinRunc(r, runcBinary); err != nil {
		return nil, err
	}
	var from string
	if r.Checkpoint == "" {
		// containerd passes pod annotations to the pause container as well.
		if spec, err := readSpec(r.Bundle); err == nil && spec.Annotations["io.kubernetes.cri.container-type"] == "container" {
			from = spec.Annotations[annRestoreFrom]
		}
	}
	saved := proto.Clone(r).(*taskAPI.CreateTaskRequest)
	if from != "" {
		if err := checkImagePath(from); err != nil {
			return nil, errgrpc.ToGRPCf(errdefs.ErrInvalidArgument, "refusing to restore from %s: %v", from, err)
		}
		if err := checkImage(from); err != nil {
			return nil, errgrpc.ToGRPCf(errdefs.ErrInvalidArgument, "refusing to restore from %s: %v", from, err)
		}
		log.G(ctx).Infof("kybernate: %s restores from %s", r.ID, from)
		r.Checkpoint = from
		if err := keepCriuLogs(r, filepath.Join(from+".restore", r.ID)); err != nil {
			return nil, err
		}
	}
	resp, err := w.TTRPCTaskService.Create(ctx, r)
	if err != nil {
		return nil, err
	}
	if from != "" {
		if err := prepareRestore(r.Bundle, from); err != nil {
			log.G(ctx).WithError(err).Errorf("kybernate: preparing the restore of %s", r.ID)
			_, _ = w.TTRPCTaskService.Delete(ctx, &taskAPI.DeleteRequest{ID: r.ID})
			return nil, errgrpc.ToGRPC(err)
		}
	}
	w.mu.Lock()
	w.ctrs[r.ID] = &ctr{create: saved, restored: from != "", changed: make(chan struct{})}
	w.mu.Unlock()
	return resp, nil
}

// Start fixes the device nodes of a container restored from another one.
// CRIU brings back /dev of the old container, the new one may have other GPUs.
func (w *wrapper) Start(ctx context.Context, r *taskAPI.StartRequest) (*taskAPI.StartResponse, error) {
	resp, err := w.TTRPCTaskService.Start(ctx, r)
	if err != nil || r.ExecID != "" {
		return resp, err
	}
	if c := w.get(r.ID); c != nil && c.restored {
		spec, err := readSpec(c.create.Bundle)
		if err == nil {
			err = syncDevices(resp.Pid, spec)
		}
		if err != nil {
			log.G(ctx).WithError(err).Warnf("kybernate: device nodes of %s", r.ID)
		}
	}
	return resp, nil
}

// Checkpoint with Exit parks the container, everything else goes to runc as is.
func (w *wrapper) Checkpoint(ctx context.Context, r *taskAPI.CheckpointTaskRequest) (*ptypes.Empty, error) {
	var opts options.CheckpointOptions
	if r.Options != nil {
		if err := typeurl.UnmarshalTo(r.Options, &opts); err != nil {
			return nil, err
		}
	}
	if !opts.Exit {
		return w.TTRPCTaskService.Checkpoint(ctx, r)
	}
	return w.park(ctx, r)
}

func (w *wrapper) park(ctx context.Context, r *taskAPI.CheckpointTaskRequest) (*ptypes.Empty, error) {
	st, err := w.TTRPCTaskService.State(ctx, &taskAPI.StateRequest{ID: r.ID})
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	c := w.ctrs[r.ID]
	if c == nil || c.phase != running {
		w.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrFailedPrecondition, "container %s is not running", r.ID)
	}
	c.pid = st.Pid
	c.set(parking)
	w.mu.Unlock()

	start := time.Now()
	holds := openHolds(ctx, c.create)
	w.pub.expect(r.ID, runtime.TaskExitEventTopic)
	if _, err := w.TTRPCTaskService.Checkpoint(ctx, r); err != nil {
		w.pub.forget(r.ID)
		closeAll(holds)
		w.mu.Lock()
		c.set(running)
		w.mu.Unlock()
		return nil, err
	}
	// The exit must be handled before the restore deletes the old process.
	if _, err := w.TTRPCTaskService.Wait(ctx, &taskAPI.WaitRequest{ID: r.ID}); err != nil {
		log.G(ctx).WithError(err).Warnf("kybernate: waiting for %s after the checkpoint", r.ID)
	}
	// Only now have the processes ended and no longer change their files.
	extras := saveExtras(c.create, r.Path)
	w.mu.Lock()
	c.holds, c.image = holds, r.Path
	c.set(parked)
	w.mu.Unlock()
	if extras != nil {
		// The image could not start another container. In this one nothing is
		// lost: its rootfs and /dev/shm are still in place, so it goes on.
		extras = fmt.Errorf("saving the rootfs and /dev/shm of %s: %w", r.ID, extras)
		log.G(ctx).WithError(extras).Errorf("kybernate: bringing %s back", r.ID)
		if _, err := w.restore(context.WithoutCancel(ctx), r.ID); err != nil {
			return nil, errgrpc.ToGRPC(fmt.Errorf("%w; bringing it back failed as well: %w", extras, err))
		}
		return nil, errgrpc.ToGRPC(extras)
	}
	log.G(ctx).Infof("kybernate: parked %s in %s after %s", r.ID, r.Path, time.Since(start).Round(time.Millisecond))
	return empty, nil
}

// Update with kybernate.io/action=restore brings a parked container back.
func (w *wrapper) Update(ctx context.Context, r *taskAPI.UpdateTaskRequest) (*ptypes.Empty, error) {
	if r.Annotations[annAction] == "restore" {
		return w.restore(ctx, r.ID)
	}
	if c := w.get(r.ID); c != nil && c.phase.hidden() {
		return nil, busy(r.ID)
	}
	return w.TTRPCTaskService.Update(ctx, r)
}

// restore brings a parked container back. The node agent also calls it after
// a restart, to find out what became of a move it started before: a park or
// restore that still runs is waited for, and a container that is back needs
// nothing.
func (w *wrapper) restore(ctx context.Context, id string) (*ptypes.Empty, error) {
	w.mu.Lock()
	c := w.ctrs[id]
	for c != nil && (c.phase == parking || c.phase == restoring) {
		ch := c.changed
		w.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil, errgrpc.ToGRPC(ctx.Err())
		}
		w.mu.Lock()
	}
	if c != nil && c.phase == running {
		w.mu.Unlock()
		return empty, nil
	}
	if c == nil || c.phase != parked {
		w.mu.Unlock()
		return nil, errgrpc.ToGRPCf(errdefs.ErrFailedPrecondition, "container %s is not parked", id)
	}
	c.set(restoring)
	w.mu.Unlock()

	start := time.Now()
	w.pub.expect(id, runtime.TaskDeleteEventTopic)
	if _, err := w.TTRPCTaskService.Delete(ctx, &taskAPI.DeleteRequest{ID: id}); err != nil {
		w.pub.forget(id)
		w.mu.Lock()
		c.set(parked)
		w.mu.Unlock()
		return nil, err
	}
	req := proto.Clone(c.create).(*taskAPI.CreateTaskRequest)
	req.Checkpoint = c.image
	w.pub.expect(id, runtime.TaskCreateEventTopic, runtime.TaskStartEventTopic)
	_, err := w.TTRPCTaskService.Create(ctx, req)
	if err == nil {
		var sr *taskAPI.StartResponse
		if sr, err = w.TTRPCTaskService.Start(ctx, &taskAPI.StartRequest{ID: id}); err == nil {
			w.mu.Lock()
			closeAll(c.holds)
			c.holds, c.pid = nil, sr.Pid
			c.gen++
			c.set(running)
			w.mu.Unlock()
			log.G(ctx).Infof("kybernate: restored %s as pid %d after %s", id, sr.Pid, time.Since(start).Round(time.Millisecond))
			return empty, nil
		}
	}
	log.G(ctx).WithError(err).Errorf("kybernate: restoring %s", id)
	w.pub.forget(id)
	w.die(id, c, 255)
	return nil, err
}

// die ends a container that has no processes and tells containerd it exited.
func (w *wrapper) die(id string, c *ctr, status uint32) {
	w.mu.Lock()
	closeAll(c.holds)
	c.holds = nil
	c.exit, c.exitedAt = status, time.Now()
	c.set(dead)
	pid, at := c.pid, c.exitedAt
	w.mu.Unlock()
	if err := w.pub.Publisher.Publish(w.pub.ctx(), runtime.TaskExitEventTopic, &eventstypes.TaskExit{
		ContainerID: id, ID: id, Pid: pid, ExitStatus: status, ExitedAt: protobuf.ToTimestamp(at),
	}); err != nil {
		log.L.WithError(err).Errorf("kybernate: publishing the exit of %s", id)
	}
}

// Wait does not return when a container is parked, only when it really ends.
func (w *wrapper) Wait(ctx context.Context, r *taskAPI.WaitRequest) (*taskAPI.WaitResponse, error) {
	if r.ExecID != "" {
		return w.TTRPCTaskService.Wait(ctx, r)
	}
	for {
		c := w.get(r.ID)
		if c == nil {
			return w.TTRPCTaskService.Wait(ctx, r)
		}
		w.mu.Lock()
		gen := c.gen
		w.mu.Unlock()
		resp, err := w.TTRPCTaskService.Wait(ctx, r)
		w.mu.Lock()
		for {
			if c.phase == running && c.gen == gen {
				w.mu.Unlock()
				return resp, err
			}
			if c.phase == running {
				break // restored, wait for the new process
			}
			if c.phase == dead {
				resp := &taskAPI.WaitResponse{ExitStatus: c.exit, ExitedAt: protobuf.ToTimestamp(c.exitedAt)}
				w.mu.Unlock()
				return resp, nil
			}
			ch := c.changed
			w.mu.Unlock()
			select {
			case <-ch:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			w.mu.Lock()
		}
		w.mu.Unlock()
	}
}

func (w *wrapper) Kill(ctx context.Context, r *taskAPI.KillRequest) (*ptypes.Empty, error) {
	if c := w.get(r.ID); c != nil && r.ExecID == "" {
		w.mu.Lock()
		p := c.phase
		w.mu.Unlock()
		switch p {
		case parked:
			log.G(ctx).Infof("kybernate: %s was killed on disk", r.ID)
			w.die(r.ID, c, 128+r.Signal)
			return empty, nil
		case parking, restoring:
			return nil, busy(r.ID)
		case dead:
			return empty, nil
		}
	}
	return w.TTRPCTaskService.Kill(ctx, r)
}

func (w *wrapper) Delete(ctx context.Context, r *taskAPI.DeleteRequest) (*taskAPI.DeleteResponse, error) {
	c := w.get(r.ID)
	if c == nil || r.ExecID != "" {
		return w.TTRPCTaskService.Delete(ctx, r)
	}
	w.mu.Lock()
	p := c.phase
	w.mu.Unlock()
	if p.hidden() {
		return nil, busy(r.ID)
	}
	resp, err := w.TTRPCTaskService.Delete(ctx, r)
	if p == dead {
		// The restore may have removed the runc container already.
		resp, err = &taskAPI.DeleteResponse{Pid: c.pid, ExitStatus: c.exit, ExitedAt: protobuf.ToTimestamp(c.exitedAt)}, nil
	}
	if err == nil {
		w.mu.Lock()
		closeAll(c.holds)
		delete(w.ctrs, r.ID)
		w.mu.Unlock()
	}
	return resp, err
}

func (w *wrapper) State(ctx context.Context, r *taskAPI.StateRequest) (*taskAPI.StateResponse, error) {
	if c := w.get(r.ID); c != nil && r.ExecID == "" {
		w.mu.Lock()
		defer w.mu.Unlock()
		if c.phase.hidden() || c.phase == dead {
			st := &taskAPI.StateResponse{
				ID: r.ID, Bundle: c.create.Bundle, Pid: c.pid, Status: task.Status_RUNNING,
				Stdin: c.create.Stdin, Stdout: c.create.Stdout, Stderr: c.create.Stderr, Terminal: c.create.Terminal,
			}
			if c.phase == dead {
				st.Status, st.ExitStatus, st.ExitedAt = task.Status_STOPPED, c.exit, protobuf.ToTimestamp(c.exitedAt)
			}
			return st, nil
		}
	}
	return w.TTRPCTaskService.State(ctx, r)
}

func (w *wrapper) Pids(ctx context.Context, r *taskAPI.PidsRequest) (*taskAPI.PidsResponse, error) {
	// containerd cleans up a shim without processes as leaked when it starts,
	// so a parked container reports its last pid.
	if c := w.get(r.ID); c != nil && w.phaseOf(c) != running {
		return &taskAPI.PidsResponse{Processes: []*task.ProcessInfo{{Pid: c.pid}}}, nil
	}
	return w.TTRPCTaskService.Pids(ctx, r)
}

func (w *wrapper) Exec(ctx context.Context, r *taskAPI.ExecProcessRequest) (*ptypes.Empty, error) {
	if c := w.get(r.ID); c != nil && w.phaseOf(c) != running {
		return nil, errgrpc.ToGRPCf(errdefs.ErrFailedPrecondition, "container %s is on disk", r.ID)
	}
	return w.TTRPCTaskService.Exec(ctx, r)
}

func (w *wrapper) Stats(ctx context.Context, r *taskAPI.StatsRequest) (*taskAPI.StatsResponse, error) {
	if c := w.get(r.ID); c != nil && w.phaseOf(c) != running {
		data, err := typeurl.MarshalAny(&stats.Metrics{})
		if err != nil {
			return nil, err
		}
		return &taskAPI.StatsResponse{Stats: typeurl.MarshalProto(data)}, nil
	}
	return w.TTRPCTaskService.Stats(ctx, r)
}

func (w *wrapper) phaseOf(c *ctr) phase {
	w.mu.Lock()
	defer w.mu.Unlock()
	return c.phase
}

// filterPublisher drops the events of a park or restore, which containerd must not see.
type filterPublisher struct {
	shim.Publisher
	mu   sync.Mutex
	skip map[string]int // "<topic> <container>" -> events still to drop
	ns   string
}

func (f *filterPublisher) ctx() context.Context {
	f.mu.Lock()
	defer f.mu.Unlock()
	return namespaces.WithNamespace(context.Background(), f.ns)
}

func (f *filterPublisher) expect(id string, topics ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range topics {
		f.skip[t+" "+id]++
	}
}

func (f *filterPublisher) forget(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.skip {
		if strings.HasSuffix(k, " "+id) {
			delete(f.skip, k)
		}
	}
}

func (f *filterPublisher) Publish(ctx context.Context, topic string, event events.Event) error {
	f.mu.Lock()
	if ns, ok := namespaces.Namespace(ctx); ok {
		f.ns = ns
	}
	drop := false
	if id := eventContainer(event); id != "" {
		k := topic + " " + id
		if n := f.skip[k]; n > 0 {
			drop = true
			if n == 1 {
				delete(f.skip, k)
			} else {
				f.skip[k] = n - 1
			}
		}
	}
	f.mu.Unlock()
	if drop {
		log.G(ctx).Infof("kybernate: hid %s of %s", topic, eventContainer(event))
		return nil
	}
	return f.Publisher.Publish(ctx, topic, event)
}

func eventContainer(e events.Event) string {
	switch v := e.(type) {
	case *eventstypes.TaskExit:
		if v.ID == v.ContainerID {
			return v.ContainerID
		}
	case *eventstypes.TaskDelete:
		return v.ContainerID
	case *eventstypes.TaskCreate:
		return v.ContainerID
	case *eventstypes.TaskStart:
		return v.ContainerID
	}
	return ""
}

// openHolds keeps the log fifos open while the container is parked. Otherwise
// containerd sees the end of the logs and stops reading them.
func openHolds(ctx context.Context, r *taskAPI.CreateTaskRequest) []*os.File {
	var holds []*os.File
	for _, p := range []string{r.Stdout, r.Stderr} {
		if p == "" || strings.Contains(p, "://") {
			continue
		}
		f, err := os.OpenFile(p, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			log.G(ctx).WithError(err).Warnf("kybernate: holding %s", p)
			continue
		}
		holds = append(holds, f)
	}
	return holds
}

func closeAll(fs []*os.File) {
	for _, f := range fs {
		_ = f.Close()
	}
}

func readSpec(bundle string) (*specs.Spec, error) {
	b, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		return nil, err
	}
	var s specs.Spec
	return &s, json.Unmarshal(b, &s)
}

func shmSource(spec *specs.Spec) string {
	for _, m := range spec.Mounts {
		if m.Destination == "/dev/shm" && m.Type == "bind" {
			return m.Source
		}
	}
	return ""
}

// saveExtras writes what a fresh container lacks next to the CRIU images:
// the files the container wrote to its rootfs and the content of /dev/shm.
// The description that makes the image complete comes last.
func saveExtras(r *taskAPI.CreateTaskRequest, dir string) error {
	spec, err := readSpec(r.Bundle)
	if err != nil {
		return err
	}
	archives, sparse := map[string]int64{}, false
	save := func(root, name string) error {
		size, holes, err := tarDir(root, filepath.Join(dir, name))
		archives[name], sparse = size, sparse || holes
		return err
	}
	for _, m := range r.Rootfs {
		for _, o := range m.Options {
			if upper, ok := strings.CutPrefix(o, "upperdir="); ok {
				if err := save(upper, rootfsDiff); err != nil {
					return fmt.Errorf("rootfs: %w", err)
				}
			}
		}
	}
	if src := shmSource(spec); src != "" {
		if err := save(src, shmContent); err != nil {
			return fmt.Errorf("/dev/shm: %w", err)
		}
	}
	return writeMeta(spec, dir, archives, sparse)
}

// prepareRestore puts those files into the new container before runc restore.
func prepareRestore(bundle, from string) error {
	if err := untarIfPresent(filepath.Join(from, rootfsDiff), filepath.Join(bundle, "rootfs")); err != nil {
		return err
	}
	spec, err := readSpec(bundle)
	if err != nil {
		return err
	}
	if dst := shmSource(spec); dst != "" {
		return untarIfPresent(filepath.Join(from, shmContent), dst)
	}
	return nil
}

// keepCriuLogs points the CRIU work directory, and with it restore.log, to dir.
func keepCriuLogs(r *taskAPI.CreateTaskRequest, dir string) error {
	opts := &options.Options{}
	if r.Options != nil {
		if err := typeurl.UnmarshalTo(r.Options, opts); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	opts.CriuWorkPath = dir
	a, err := typeurl.MarshalAnyToProto(opts)
	if err != nil {
		return err
	}
	r.Options = a
	return nil
}

// pinRunc makes the container use the given runc, unless its options name
// one already.
func pinRunc(r *taskAPI.CreateTaskRequest, binary string) error {
	if binary == "" {
		return nil
	}
	opts := &options.Options{}
	if r.Options != nil {
		if err := typeurl.UnmarshalTo(r.Options, opts); err != nil {
			return err
		}
	}
	if opts.BinaryName != "" {
		return nil
	}
	opts.BinaryName = binary
	a, err := typeurl.MarshalAnyToProto(opts)
	if err != nil {
		return err
	}
	r.Options = a
	return nil
}
