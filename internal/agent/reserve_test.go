package agent

import (
	"context"
	"io"
	"log/slog"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	pluginapi "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/allocation"
	"github.com/kybernate/kybernate/internal/deviceplugin"
	"github.com/kybernate/kybernate/internal/lease"
)

// lateAllocations runs a hook after it took its snapshot, like a kubelet
// that grants a GPU right after it was asked.
type lateAllocations struct{ after func() }

func (l *lateAllocations) List(context.Context) ([]allocation.Allocation, error) {
	if l.after != nil {
		l.after()
	}
	return nil, nil
}

// notRecovered is a workload manager right after the start of the agent.
type notRecovered struct{}

func (notRecovered) LeaseHolders() map[string]v1alpha1.PodReference { return nil }
func (notRecovered) Kick()                                          {}
func (notRecovered) Recovered() bool                                { return false }

func reserveEnv(t *testing.T) (*Agent, *deviceplugin.Plugin, *lateAllocations, func(gpus ...string)) {
	t.Helper()
	ctx := context.Background()
	c := newClient(t, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "gpu-node-1", UID: "n"}})
	allocs := &lateAllocations{}
	a := newAgent(c, fakeSource{node: twoGPUs()}, allocs)
	pl := deviceplugin.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	a.Devices, a.Leases = pl, lease.NewManager()
	if err := a.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	return a, pl, allocs, func(gpus ...string) {
		t.Helper()
		n := getGPUNode(t, c)
		n.Spec.ReservedGPUs = gpus
		if err := c.Update(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
}

func allocate(pl *deviceplugin.Plugin, gpu string) error {
	_, err := pl.Allocate(context.Background(), &pluginapi.AllocateRequest{ContainerRequests: []*pluginapi.ContainerAllocateRequest{{DevicesIds: []string{gpu}}}})
	return err
}

func acquire(a *Agent) error {
	_, err := a.Leases.Acquire(lease.Holder{Pod: "k", ContainerID: "k"}, 1, nil, nil)
	return err
}

func TestAReservedGPUNeverGoesToBothSides(t *testing.T) {
	t.Run("allocated while it is being reserved", func(t *testing.T) {
		a, pl, allocs, reserve := reserveEnv(t)
		reserve("GPU-a")
		var granted error
		allocs.after = func() { granted = allocate(pl, "GPU-a") }
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if granted == nil {
			t.Fatal("the device plugin granted a GPU that was reserved before the kubelet was asked")
		}
		if err := acquire(a); err != nil {
			t.Fatalf("the reserved GPU is not in the pool: %v", err)
		}
	})
	t.Run("allocated right before", func(t *testing.T) {
		a, pl, _, reserve := reserveEnv(t)
		if err := allocate(pl, "GPU-a"); err != nil {
			t.Fatal(err)
		}
		reserve("GPU-a") // the kubelet does not list the allocation yet
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := acquire(a); err == nil {
			t.Fatal("a GPU granted to a regular pod a moment ago was leased")
		}
		if !a.pending.Load() {
			t.Fatal("the agent does not look again soon")
		}
	})
	t.Run("released while a workload holds it", func(t *testing.T) {
		a, pl, allocs, reserve := reserveEnv(t)
		reserve("GPU-a")
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		reserve()
		allocs.after = func() {
			if err := acquire(a); err == nil {
				t.Error("a GPU offered to regular pods again was leased")
			}
		}
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := allocate(pl, "GPU-a"); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("released, leased, and the agent restarted", func(t *testing.T) {
		a, _, _, _ := reserveEnv(t)
		n := getGPUNode(t, a.Client)
		n.Status.GPUs[0].LeasedTo = &v1alpha1.PodReference{Namespace: "ml", Name: "m"}
		if err := a.Client.Status().Update(context.Background(), n); err != nil {
			t.Fatal(err)
		}
		pl := deviceplugin.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
		a.Devices, a.Leases, a.Workloads = pl, lease.NewManager(), notRecovered{}
		if err := a.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		if err := allocate(pl, n.Status.GPUs[0].UUID); err == nil {
			t.Fatal("a GPU in use was offered to regular pods after the restart")
		}
	})
}
