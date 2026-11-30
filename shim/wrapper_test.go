package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	taskAPI "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types/runc/options"
	"github.com/containerd/typeurl/v2"

	eventstypes "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/containerd/v2/core/runtime"
)

type recorder struct{ topics []string }

func (r *recorder) Publish(_ context.Context, topic string, _ events.Event) error {
	r.topics = append(r.topics, topic)
	return nil
}
func (r *recorder) Close() error { return nil }

// The publisher hides exactly the expected events of a park or restore.
func TestFilterPublisherDropsExpectedEvents(t *testing.T) {
	rec := &recorder{}
	f := &filterPublisher{Publisher: rec, skip: map[string]int{}}
	f.expect("c1", runtime.TaskExitEventTopic)
	ctx := context.Background()
	exit := &eventstypes.TaskExit{ContainerID: "c1", ID: "c1"}
	_ = f.Publish(ctx, runtime.TaskExitEventTopic, exit) // hidden
	_ = f.Publish(ctx, runtime.TaskExitEventTopic, exit) // a real exit later
	_ = f.Publish(ctx, runtime.TaskExitEventTopic, &eventstypes.TaskExit{ContainerID: "c2", ID: "c2"})
	if len(rec.topics) != 2 {
		t.Fatalf("published %v, want the second exit of c1 and the exit of c2", rec.topics)
	}
	// An exec ending is not the container's exit and is never hidden.
	f.expect("c3", runtime.TaskExitEventTopic)
	_ = f.Publish(ctx, runtime.TaskExitEventTopic, &eventstypes.TaskExit{ContainerID: "c3", ID: "exec-1"})
	if len(rec.topics) != 3 {
		t.Fatalf("an exec exit was hidden: %v", rec.topics)
	}
	f.forget("c3")
	if len(f.skip) != 0 {
		t.Fatalf("forget left %v", f.skip)
	}
}

func TestPinRunc(t *testing.T) {
	r := &taskAPI.CreateTaskRequest{}
	if err := pinRunc(r, "/opt/k3s/bin/runc"); err != nil {
		t.Fatal(err)
	}
	opts := &options.Options{}
	if err := typeurl.UnmarshalTo(r.Options, opts); err != nil || opts.BinaryName != "/opt/k3s/bin/runc" {
		t.Fatalf("binary %q %v", opts.BinaryName, err)
	}
	opts.BinaryName = "/custom/runc"
	a, _ := typeurl.MarshalAnyToProto(opts)
	r.Options = a
	_ = pinRunc(r, "/opt/k3s/bin/runc")
	_ = typeurl.UnmarshalTo(r.Options, opts)
	if opts.BinaryName != "/custom/runc" {
		t.Fatalf("a configured runc was replaced: %q", opts.BinaryName)
	}
}

func TestLookPathKeepsTheOrder(t *testing.T) {
	first, second := t.TempDir(), t.TempDir()
	for _, d := range []string{first, second} {
		if err := os.WriteFile(filepath.Join(d, "runc"), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := lookPath("runc", first+string(os.PathListSeparator)+second); got != filepath.Join(first, "runc") {
		t.Fatalf("got %q", got)
	}
	if got := lookPath("runc", t.TempDir()); got != "" {
		t.Fatalf("got %q for a directory without runc", got)
	}
}
