package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"

	bootapi "github.com/containerd/containerd/api/runtime/bootstrap/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/anypb"
)

// containerd 2.3 changed how it starts a shim: it sends BootstrapParams to
// the start command and reads a BootstrapResult. Before, the parameters were
// flags and environment variables, stdin held only the options of the
// runtime, and the answer was JSON. The shim library speaks only the new
// protocol, so for an older containerd the start command translates.

// maxBootstrap bounds what the start command reads from containerd.
const maxBootstrap = 10 << 20

// legacyParams returns the parameters of a start command that an older
// containerd called, or nil if args are no start command or input holds the
// parameters of the new protocol.
func legacyParams(args []string, env func(string) string, input []byte) (*bootapi.BootstrapParams, error) {
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	namespace := fs.String("namespace", "", "")
	id := fs.String("id", "", "")
	address := fs.String("address", "", "")
	binary := fs.String("publish-binary", "", "")
	debug := fs.Bool("debug", false, "")
	fs.String("bundle", "", "")
	if err := fs.Parse(args); err != nil || fs.Arg(0) != "start" {
		return nil, nil
	}
	params := &bootapi.BootstrapParams{}
	if len(input) > 0 && proto.Unmarshal(input, params) == nil && params.InstanceID == *id && params.Namespace == *namespace {
		return nil, nil
	}
	params = &bootapi.BootstrapParams{
		InstanceID:             *id,
		Namespace:              *namespace,
		ContainerdGrpcAddress:  *address,
		ContainerdTtrpcAddress: env("TTRPC_ADDRESS"),
		ContainerdBinary:       *binary,
	}
	if *debug {
		params.LogLevel = bootapi.LogLevel_LOG_LEVEL_DEBUG
	}
	if len(input) > 0 {
		opts := &anypb.Any{}
		if err := proto.Unmarshal(input, opts); err != nil {
			return nil, fmt.Errorf("reading the options of the runtime: %w", err)
		}
		if err := params.AddExtension(opts); err != nil {
			return nil, err
		}
	}
	return params, nil
}

// legacyResult translates the answer of the start command for an older
// containerd.
func legacyResult(output []byte) ([]byte, error) {
	res := &bootapi.BootstrapResult{}
	if err := proto.Unmarshal(output, res); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"version": res.Version, "address": res.Address, "protocol": res.Protocol})
}

// bridge calls run, the shim library, and translates for an older
// containerd if one called the start command. run ends the process itself
// when it fails.
func bridge(args []string, run func()) error {
	if len(args) == 0 || args[len(args)-1] != "start" {
		run()
		return nil
	}
	stdin, stdout := os.Stdin, os.Stdout
	input, err := io.ReadAll(io.LimitReader(stdin, maxBootstrap))
	if err != nil {
		return fmt.Errorf("reading stdin: %w", err)
	}
	params, err := legacyParams(args, os.Getenv, input)
	if err != nil {
		return err
	}
	if params != nil {
		if input, err = proto.Marshal(params); err != nil {
			return err
		}
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return err
	}
	go func() {
		_, _ = io.Copy(inW, bytes.NewReader(input))
		_ = inW.Close()
	}()
	os.Stdin = inR
	defer func() { os.Stdin, os.Stdout = stdin, stdout }()
	if params == nil {
		run()
		return nil
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return err
	}
	os.Stdout = outW
	run() // the answer is an address, it fits into the pipe
	_ = outW.Close()
	output, err := io.ReadAll(outR)
	if err != nil {
		return err
	}
	answer, err := legacyResult(output)
	if err != nil {
		return fmt.Errorf("translating the answer of the shim: %w", err)
	}
	_, err = stdout.Write(answer)
	return err
}
