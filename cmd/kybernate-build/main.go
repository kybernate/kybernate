// Command kybernate-build turns a running inference server into an image on
// its node's disk, as a Kubernetes Job. See package build for the steps.
//
// The pod must carry kybernate.io/keep-image: "true", so that the image
// stays after the pod is deleted and later pods can restore from it. Models
// of Kybernate's gateway are built by the gateway itself.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/build"
)

func main() {
	var o build.Options
	var inputs string
	var timeout time.Duration
	flag.StringVar(&o.Namespace, "namespace", "", "namespace of the build pod (default: the namespace of this pod)")
	flag.StringVar(&o.Pod, "pod", "", "the build pod, with the RuntimeClass kybernate and kybernate.io/keep-image: \"true\"")
	flag.IntVar(&o.Port, "port", 8000, "port of the server in the pod")
	flag.StringVar(&o.URL, "url", "", "base URL of the server, instead of the pod's IP and --port")
	flag.StringVar(&inputs, "input-tokens", "128,1024,4096", "comma-separated approximate prompt lengths to warm up")
	flag.IntVar(&o.Output, "output-tokens", 64, "tokens to generate per warm-up request")
	flag.IntVar(&o.Requests, "requests", 16, "warm-up requests per prompt length")
	flag.IntVar(&o.Concurrency, "concurrency", 8, "warm-up requests at the same time")
	flag.BoolVar(&o.SkipWarmUp, "skip-warm-up", false, "write the image as soon as the pod is ready")
	flag.DurationVar(&timeout, "timeout", 30*time.Minute, "how long the whole build may take")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	for _, s := range strings.Split(inputs, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n <= 0 || n > build.MaxInputTokens {
			log.Error("invalid --input-tokens", "value", s)
			os.Exit(2)
		}
		o.Inputs = append(o.Inputs, n)
	}
	if o.Namespace == "" {
		if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
			o.Namespace = strings.TrimSpace(string(b))
		}
	}
	if o.Pod == "" || o.Namespace == "" {
		log.Error("--pod and --namespace are needed")
		os.Exit(2)
	}
	if err := run(log, o, timeout); err != nil {
		log.Error("build failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, o build.Options, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	b := &build.Builder{Client: c, Log: log, HTTP: &http.Client{}, Poll: 2 * time.Second}
	_, err = b.Build(ctx, o)
	return err
}
