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
	"time"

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
	signingKey := flag.String("create-signing-key", "", "create the Secret with the key for image signatures, given as namespace/name, unless it exists, and exit")
	flag.Parse()

	if *installShim != "" {
		if err := nodeagent.InstallShim(*installShim); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if *signingKey != "" {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		created, err := nodeagent.CreateSigningKey(ctx, *signingKey)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1) //nolint:gocritic // the context ends with the process
		}
		if created {
			fmt.Println("created the key for image signatures in the Secret", *signingKey)
		} else {
			fmt.Println("the Secret", *signingKey, "exists, keeping its key")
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
