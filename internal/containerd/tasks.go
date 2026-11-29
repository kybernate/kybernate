// Package containerd moves containers to disk and back through containerd's
// task API. The work is done by Kybernate's containerd shim behind the
// runtime handler of the RuntimeClass kybernate:
//
//   - A checkpoint with Exit and an image path writes the container with CRIU
//     to that directory and ends its processes. The shim keeps reporting the
//     container as running, so neither containerd nor the kubelet react.
//   - An update with the annotation kybernate.io/action=restore brings the
//     processes back from that directory into the same container.
package containerd

import (
	"context"
	"fmt"
	"os"

	tasks "github.com/containerd/containerd/api/services/tasks/v1"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/typeurl/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
)

// DefaultNamespace is the containerd namespace of Kubernetes containers.
const DefaultNamespace = "k8s.io"

// ActionAnnotation and ActionRestore ask the shim to restore a parked container.
const (
	ActionAnnotation = "kybernate.io/action"
	ActionRestore    = "restore"
)

// Tasks talks to containerd's task service.
type Tasks struct {
	conn      *grpc.ClientConn
	client    tasks.TasksClient
	namespace string
}

// Dial connects to containerd's socket. The connection is established lazily.
func Dial(socket, namespace string) (*Tasks, error) {
	if namespace == "" {
		namespace = DefaultNamespace
	}
	conn, err := grpc.NewClient("unix://"+socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("connecting to containerd at %s: %w", socket, err)
	}
	return &Tasks{conn: conn, client: tasks.NewTasksClient(conn), namespace: namespace}, nil
}

// Close closes the connection.
func (t *Tasks) Close() error { return t.conn.Close() }

func (t *Tasks) ctx(ctx context.Context) context.Context {
	return metadata.AppendToOutgoingContext(ctx, "containerd-namespace", t.namespace)
}

// Park writes the container to dir and ends its processes. CRIU keeps its
// work files and logs in dir.work.
func (t *Tasks) Park(ctx context.Context, containerID, dir string) error {
	for _, d := range []string{dir, dir + ".work"} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	opts, err := typeurl.MarshalAnyToProto(&options.CheckpointOptions{Exit: true, ImagePath: dir, WorkPath: dir + ".work"})
	if err != nil {
		return err
	}
	if _, err := t.client.Checkpoint(t.ctx(ctx), &tasks.CheckpointTaskRequest{ContainerID: containerID, Options: opts}); err != nil {
		return fmt.Errorf("writing container %s to disk: %w", containerID, err)
	}
	return nil
}

// Restore brings a parked container back from its directory.
func (t *Tasks) Restore(ctx context.Context, containerID string) error {
	_, err := t.client.Update(t.ctx(ctx), &tasks.UpdateTaskRequest{
		ContainerID: containerID,
		Annotations: map[string]string{ActionAnnotation: ActionRestore},
	})
	if err != nil {
		return fmt.Errorf("reading container %s back from disk: %w", containerID, err)
	}
	return nil
}
