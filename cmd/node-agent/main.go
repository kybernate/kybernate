// Command node-agent runs on every GPU node. It collects the GPU inventory
// through NVML and the GPU allocations through the kubelet's PodResources API
// and publishes both as the GPUNode resource of its node.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/go-logr/logr"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/kybernate/kybernate/internal/nodeagent"
	"github.com/kybernate/kybernate/internal/version"
)

func main() {
	c := nodeagent.Config{NodeName: os.Getenv("NODE_NAME")}
	c.RegisterFlags(flag.CommandLine)
	showVersion := flag.Bool("version", false, "print the version and exit")
	installShim := flag.String("install-shim", "", "copy Kybernate's containerd shim and kybernate-launch from the image into this directory and exit")
	flag.Parse()

	if *installShim != "" {
		if err := nodeagent.InstallShim(*installShim); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *showVersion {
		fmt.Println(version.String())
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// controller-runtime logs API warnings, for example about unknown fields.
	ctrllog.SetLogger(logr.FromSlogHandler(log.Handler()))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := nodeagent.Run(ctx, log, c); err != nil {
		log.Error("node agent stopped", "error", err)
		os.Exit(1)
	}
}
