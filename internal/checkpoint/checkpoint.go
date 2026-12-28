// Package checkpoint moves the GPU state of a container's CUDA processes into
// host memory and back, with NVIDIA's cuda-checkpoint.
//
// The processes keep running while they are suspended: cuda-checkpoint locks
// their CUDA calls, copies the GPU memory into the process's host memory and
// releases the GPU. Restoring copies it back, optionally onto other GPUs.
package checkpoint

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// States reported by cuda-checkpoint --get-state.
const (
	StateRunning      = "running"
	StateLocked       = "locked"
	StateCheckpointed = "checkpointed"
)

// Tool runs cuda-checkpoint.
type Tool struct {
	// Path of the cuda-checkpoint binary.
	Path string
	// LockTimeout is how long a lock waits for running CUDA work.
	LockTimeout time.Duration
	// Timeout bounds every call of cuda-checkpoint, 5 minutes by default.
	// A call that does not finish in time is killed and fails with
	// ErrStateUnknown.
	Timeout time.Duration
	// Run executes a command and returns its combined output. It defaults to
	// exec.CommandContext.
	Run func(ctx context.Context, name string, args ...string) ([]byte, error)
}

func (t Tool) run(ctx context.Context, args ...string) (string, error) {
	run := t.Run
	if run == nil {
		run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			return exec.CommandContext(ctx, name, args...).CombinedOutput() // #nosec G204 -- the configured cuda-checkpoint binary
		}
	}
	path := t.Path
	if path == "" {
		path = "cuda-checkpoint"
	}
	timeout := t.Timeout
	if timeout == 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	what := "cuda-checkpoint " + strings.Join(args[:2], " ")
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%s was not started: %w", what, err)
	}
	out, err := run(ctx, path, args...)
	msg := strings.TrimSpace(string(out))
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return msg, fmt.Errorf("%s did not finish within %s: %w", what, timeout, ErrStateUnknown)
		}
		if ctx.Err() != nil {
			return msg, fmt.Errorf("%s was cancelled: %w: %w", what, ctx.Err(), ErrStateUnknown)
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) && !exit.Exited() {
			return msg, fmt.Errorf("%s was killed: %w: %w", what, err, ErrStateUnknown)
		}
		if msg == "" {
			return msg, err
		}
		return msg, errors.New(msg)
	}
	return msg, nil
}

// DefaultTimeout bounds a call of cuda-checkpoint when Tool.Timeout is not set.
const DefaultTimeout = 5 * time.Minute

// State returns the CUDA state of a process. It fails for processes that do
// not use CUDA, and with ErrStateUnknown if cuda-checkpoint could not be
// asked.
func (t Tool) State(ctx context.Context, pid int) (string, error) {
	st, err := t.run(ctx, "--get-state", "--pid", strconv.Itoa(pid))
	if err != nil {
		var notStarted *exec.Error
		var path *os.PathError
		if errors.As(err, &notStarted) || errors.As(err, &path) {
			return "", fmt.Errorf("%w: %w", err, ErrStateUnknown)
		}
		return "", stateError(err)
	}
	return st, nil
}

// Lock blocks further CUDA calls of the process and waits for running work.
func (t Tool) Lock(ctx context.Context, pid int) error {
	timeout := t.LockTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	_, err := t.run(ctx, "--action", "lock", "--pid", strconv.Itoa(pid), "--timeout", strconv.FormatInt(timeout.Milliseconds(), 10))
	return err
}

// Checkpoint moves the GPU memory of a locked process into host memory.
func (t Tool) Checkpoint(ctx context.Context, pid int) error {
	_, err := t.run(ctx, "--action", "checkpoint", "--pid", strconv.Itoa(pid))
	return err
}

// Restore moves the GPU memory back. deviceMap maps every GPU the process
// sees from its current physical GPU to the new one; nil keeps the GPUs.
func (t Tool) Restore(ctx context.Context, pid int, deviceMap map[string]string) error {
	args := []string{"--action", "restore", "--pid", strconv.Itoa(pid)}
	if len(deviceMap) > 0 {
		args = append(args, "--device-map", FormatDeviceMap(deviceMap))
	}
	_, err := t.run(ctx, args...)
	return err
}

// Unlock lets the process continue.
func (t Tool) Unlock(ctx context.Context, pid int) error {
	_, err := t.run(ctx, "--action", "unlock", "--pid", strconv.Itoa(pid))
	return err
}

// FormatDeviceMap formats a device map as old=new,old=new, sorted.
func FormatDeviceMap(m map[string]string) string {
	pairs := make([]string, 0, len(m))
	for from, to := range m {
		pairs = append(pairs, from+"="+to)
	}
	slices.Sort(pairs)
	return strings.Join(pairs, ",")
}

// Procfs finds the processes of containers in a proc file system. The node
// agent runs in the host's PID namespace, so /proc shows every process.
type Procfs struct {
	// Root is the mount point, /proc by default.
	Root string
}

// ContainerPIDs returns the PIDs of every process whose cgroup belongs to
// the container, sorted.
func (p Procfs) ContainerPIDs(containerID string) ([]int, error) {
	if containerID == "" {
		return nil, errors.New("no container ID")
	}
	root := p.Root
	if root == "" {
		root = "/proc"
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, e.Name(), "cgroup"))
		if err != nil {
			continue // the process ended meanwhile
		}
		if bytes.Contains(raw, []byte(containerID)) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids, nil
}

// Process is a CUDA process of a container.
type Process struct {
	PID   int
	State string
}

// CUDAProcesses returns the processes of a container that use CUDA, with
// their state. It fails if the state of a process is unknown.
func CUDAProcesses(ctx context.Context, t Tool, p Procfs, containerID string) ([]Process, error) {
	pids, err := p.ContainerPIDs(containerID)
	if err != nil {
		return nil, err
	}
	var out []Process
	for _, pid := range pids {
		st, err := t.State(ctx, pid)
		if errors.Is(err, ErrStateUnknown) {
			return nil, fmt.Errorf("process %d: %w", pid, err)
		}
		if err != nil {
			continue
		}
		out = append(out, Process{PID: pid, State: st})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no CUDA process in container %s", shortID(containerID))
	}
	return out, nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// Environ returns the environment of a process.
func (p Procfs) Environ(pid int) (map[string]string, error) {
	root := p.Root
	if root == "" {
		root = "/proc"
	}
	raw, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "environ"))
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, kv := range strings.Split(string(raw), "\x00") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env, nil
}

// InCheckpointJob reports whether the process belongs to a job launched with
// cuda-checkpoint --launch-job: the CUDA driver of every process of the job
// keeps the job file open, the memfd of cuda-checkpoint or the copy that
// kybernate-launch makes of it.
func (p Procfs) InCheckpointJob(pid int) (bool, error) {
	root := p.Root
	if root == "" {
		root = "/proc"
	}
	dir := filepath.Join(root, strconv.Itoa(pid), "fd")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		target, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err == nil && (strings.Contains(target, "cudacheckpointjobfile") || strings.HasSuffix(target, "/.kybernate-cuda-job")) {
			return true, nil
		}
	}
	return false, nil
}

// ResidentBytes returns the resident memory of a process: its own, and the
// files and shared memory it maps, which other processes may map as well.
func (p Procfs) ResidentBytes(pid int) (private, shared int64, err error) {
	root := p.Root
	if root == "" {
		root = "/proc"
	}
	raw, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		name, v, _ := strings.Cut(line, ":")
		if name != "RssAnon" && name != "RssFile" && name != "RssShmem" {
			continue
		}
		kb, err := strconv.ParseInt(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "kB")), 10, 64)
		if err != nil {
			return 0, 0, fmt.Errorf("reading the memory of process %d: %w", pid, err)
		}
		if name == "RssAnon" {
			private += kb << 10
		} else {
			shared += kb << 10
		}
	}
	return private, shared, nil
}

// maxConnections bounds the result of ExternalConnections. A container can
// open any number of connections, and the caller only names a few of them.
const maxConnections = 16

// ExternalConnections lists the established TCP connections in the network
// namespace of a process whose remote end is not the loopback interface, as
// "address:port" of the remote end, at most maxConnections of them.
func (p Procfs) ExternalConnections(pid int) ([]string, error) {
	root := p.Root
	if root == "" {
		root = "/proc"
	}
	var out []string
	for _, f := range []string{"tcp", "tcp6"} {
		var err error
		if out, err = readConnections(filepath.Join(root, strconv.Itoa(pid), "net", f), out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readConnections appends the external connections in a file such as
// /proc/net/tcp to out. It reads line by line: the file grows with every
// socket of the container and can be larger than the agent's memory.
func readConnections(path string, out []string) ([]string, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Scan() // the header
	for len(out) < maxConnections && sc.Scan() {
		// The fields are: number, local address, remote address, state.
		var remote, state []byte
		n := 0
		for field := range bytes.FieldsSeq(sc.Bytes()) {
			switch n++; n {
			case 3:
				remote = field
			case 4:
				state = field
			}
			if n == 4 {
				break
			}
		}
		if string(state) != "01" { // ESTABLISHED
			continue
		}
		ip, port, ok := parseProcAddr(string(remote))
		if !ok || ip.IsLoopback() {
			continue
		}
		out = append(out, net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	return out, nil
}

// parseProcAddr parses an address of /proc/net/tcp: hexadecimal IP in host
// byte order per 32-bit word, a colon and the hexadecimal port.
func parseProcAddr(s string) (net.IP, int, bool) {
	addr, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return nil, 0, false
	}
	b, err := hex.DecodeString(addr)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil, 0, false
	}
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	return ip, int(port), true
}
