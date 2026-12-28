package main

import (
	"encoding/json"
	"io"
	"os"
	"testing"

	bootapi "github.com/containerd/containerd/api/runtime/bootstrap/v1"
	"github.com/containerd/containerd/api/types/runc/options"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

var startArgs = []string{"-namespace", "k8s.io", "-address", "/run/containerd/containerd.sock", "-publish-binary", "/usr/bin/containerd", "-id", "abc", "-debug", "start"}

// start runs the start command with input on stdin through the bridge. It
// returns what the shim library read and what containerd gets.
func start(t *testing.T, args []string, input []byte, result *bootapi.BootstrapResult) (seen, answer []byte) {
	t.Helper()
	t.Setenv("TTRPC_ADDRESS", "/run/containerd/containerd.sock.ttrpc")
	inR, inW, _ := os.Pipe()
	outR, outW, _ := os.Pipe()
	_, _ = inW.Write(input)
	_ = inW.Close()
	oldIn, oldOut := os.Stdin, os.Stdout
	os.Stdin, os.Stdout = inR, outW
	err := bridge(args, func() {
		seen, _ = io.ReadAll(os.Stdin)
		b, _ := proto.Marshal(result)
		_, _ = os.Stdout.Write(b)
	})
	os.Stdin, os.Stdout = oldIn, oldOut
	_ = outW.Close()
	if err != nil {
		t.Fatal(err)
	}
	answer, _ = io.ReadAll(outR)
	return seen, answer
}

func TestAnOlderContainerdStartsTheShim(t *testing.T) {
	opts, _ := anypb.New(&options.Options{SystemdCgroup: true, ShimCgroup: "/shims"})
	input, _ := proto.Marshal(opts)
	result := &bootapi.BootstrapResult{Version: 3, Address: "unix:///run/containerd/s/1", Protocol: "ttrpc"}
	for name, in := range map[string][]byte{"with options": input, "without": nil} {
		seen, answer := start(t, startArgs, in, result)
		params := &bootapi.BootstrapParams{}
		if err := proto.Unmarshal(seen, params); err != nil {
			t.Fatal(err)
		}
		if params.InstanceID != "abc" || params.Namespace != "k8s.io" || params.ContainerdGrpcAddress != "/run/containerd/containerd.sock" ||
			params.ContainerdTtrpcAddress != "/run/containerd/containerd.sock.ttrpc" || params.LogLevel != bootapi.LogLevel_LOG_LEVEL_DEBUG {
			t.Fatalf("%s: parameters %v", name, params)
		}
		got := &options.Options{}
		if found, err := params.FindExtension(got); err != nil || found != (in != nil) || (found && got.ShimCgroup != "/shims") {
			t.Fatalf("%s: options %v %v %v", name, found, got, err)
		}
		var a struct {
			Version           int
			Address, Protocol string
		}
		if err := json.Unmarshal(answer, &a); err != nil || a.Version != 3 || a.Address != result.Address || a.Protocol != "ttrpc" {
			t.Fatalf("%s: answer %s %v", name, answer, err)
		}
	}
}

func TestTheNewStartProtocolIsLeftAlone(t *testing.T) {
	input, _ := proto.Marshal(&bootapi.BootstrapParams{InstanceID: "abc", Namespace: "k8s.io", ContainerdVersion: "2.4.0"})
	result := &bootapi.BootstrapResult{Version: 3, Address: "unix:///run/containerd/s/1", Protocol: "ttrpc"}
	seen, answer := start(t, startArgs, input, result)
	want, _ := proto.Marshal(result)
	if string(seen) != string(input) || string(answer) != string(want) {
		t.Fatalf("changed the new protocol: %q, %q", seen, answer)
	}
}
