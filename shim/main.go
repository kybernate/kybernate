// Command containerd-shim-kybernate-v2 is a runc shim that can move a
// container to disk and back without containerd or the kubelet noticing.
//
// It is the runc v2 shim of containerd with a wrapper around its task service:
//
//   - Checkpoint with Exit and an image path parks the container. runc and CRIU
//     write it to disk and end its processes, the wrapper hides that exit.
//   - Update with the annotation kybernate.io/action=restore brings it back
//     with runc restore into the same container.
//   - Create of a container whose spec carries kybernate.io/restore-from starts
//     it with runc restore from that directory instead of runc create. The
//     node agent sets this container annotation through NRI.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/manager"
	"github.com/containerd/containerd/v2/cmd/containerd-shim-runc-v2/task"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/containerd/v2/pkg/shutdown"
	"github.com/containerd/containerd/v2/plugins"
	"github.com/containerd/plugin"
	"github.com/containerd/plugin/registry"
)

func init() {
	registry.Register(&plugin.Registration{
		Type:     plugins.TTRPCPlugin,
		ID:       "task",
		Requires: []plugin.Type{plugins.EventPlugin, plugins.InternalPlugin},
		InitFn: func(ic *plugin.InitContext) (any, error) {
			pp, err := ic.GetByID(plugins.EventPlugin, "publisher")
			if err != nil {
				return nil, err
			}
			ss, err := ic.GetByID(plugins.InternalPlugin, "shutdown")
			if err != nil {
				return nil, err
			}
			w := newWrapper(pp.(shim.Publisher))
			inner, err := task.NewTaskService(ic.Context, w.pub, ss.(shutdown.Service))
			if err != nil {
				return nil, err
			}
			w.TTRPCTaskService = inner
			return w, nil
		},
	})
}

// runcBinary is the runc that containerd's PATH finds, the one of the
// distribution. Containers run with it even though the shim changes PATH.
var runcBinary string

// envContainerdPath keeps containerd's PATH for the shim process that the
// start command spawns, which inherits the changed PATH.
const envContainerdPath = "KYBERNATE_CONTAINERD_PATH"

func main() {
	orig, ok := os.LookupEnv(envContainerdPath)
	if !ok {
		orig = os.Getenv("PATH")
		_ = os.Setenv(envContainerdPath, orig)
	}
	runcBinary = lookPath("runc", orig)
	// CRIU dumps tmpfs mounts with tar and needs GNU tar. K3s puts its BusyBox
	// tools first in the PATH it hands to containerd and its shims.
	_ = os.Setenv("PATH", "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:"+orig)
	err := bridge(os.Args[1:], func() {
		shim.RunShim(context.Background(), manager.NewShimManager("io.containerd.runc.v2"))
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "containerd-shim-kybernate-v2:", err)
		os.Exit(1)
	}
}

// lookPath finds an executable in the directories of path, or returns "".
func lookPath(name, path string) string {
	for _, dir := range filepath.SplitList(path) {
		p := filepath.Join(dir, name)
		fi, err := os.Stat(p) // #nosec G703 -- PATH of containerd
		if err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			return p
		}
	}
	return ""
}
