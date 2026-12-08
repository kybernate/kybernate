// Command kybernate-launch starts the command of a container that the node
// agent launches as a cuda-checkpoint job:
//
//	cuda-checkpoint --launch-job kybernate-launch <command> [args...]
//
// cuda-checkpoint creates the job file as a memfd and names it in
// CUDA_CHECKPOINT_JOB_FILE as /proc/<pid>/fd/<n>. Other processes of the
// container often may not open that path: the default AppArmor profile of
// containerd forbids reading the file descriptors of another process. So
// kybernate-launch copies the job file to a regular file, as NVIDIA's own
// example does, points CUDA_CHECKPOINT_JOB_FILE there and replaces itself with
// the command. It is static, so it runs in any image.
package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const envJobFile = "CUDA_CHECKPOINT_JOB_FILE"

// copyDirs are tried in order for the copy of the job file; /dev/shm is a
// tmpfs in every Kubernetes container.
var copyDirs = []string{"/dev/shm", "/tmp", "/run"}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: kybernate-launch <command> [args...]")
		os.Exit(2)
	}
	if src := os.Getenv(envJobFile); src != "" {
		dst, err := copyJobFile(src)
		if err != nil {
			fmt.Fprintln(os.Stderr, "kybernate-launch: copying the cuda-checkpoint job file:", err)
			os.Exit(1)
		}
		if err := os.Setenv(envJobFile, dst); err != nil {
			fmt.Fprintln(os.Stderr, "kybernate-launch:", err)
			os.Exit(1)
		}
	}
	path, err := exec.LookPath(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "kybernate-launch:", err)
		os.Exit(127)
	}
	err = syscall.Exec(path, os.Args[1:], os.Environ()) // #nosec G204 G702 -- runs the container's own command
	fmt.Fprintln(os.Stderr, "kybernate-launch:", err)
	os.Exit(126)
}

func copyJobFile(src string) (string, error) {
	in, err := os.Open(src) // #nosec G703 -- the job file named by cuda-checkpoint
	if err != nil {
		return "", err
	}
	defer func() { _ = in.Close() }()
	var errs []error
	for _, dir := range copyDirs {
		dst := filepath.Join(dir, ".kybernate-cuda-job")
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if _, err := in.Seek(0, io.SeekStart); err == nil {
			_, err = io.Copy(out, in)
			if cerr := out.Close(); err == nil {
				err = cerr
			}
			if err == nil {
				return dst, nil
			}
		}
		errs = append(errs, err)
	}
	return "", fmt.Errorf("no writable directory for the copy: %v", errs)
}
