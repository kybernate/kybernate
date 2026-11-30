// Command kybernate-build turns a running inference server into an image on
// its node's disk, as a Kubernetes Job:
//
//  1. It waits until the build pod is ready.
//  2. It warms the server up with synthetic requests of the configured input
//     lengths and concurrency, so that kernels are compiled and CUDA graphs
//     captured for them.
//  3. It waits until the server has no request running or waiting.
//  4. It sets the pod's GPUWorkload to Disk and waits until the image is
//     written.
//
// The pod must carry kybernate.io/keep-image: "true", so that the image
// stays after the pod is deleted and later pods can restore from it. The
// server must speak the OpenAI chat API, as vLLM does.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

type options struct {
	namespace, pod string
	port           int
	url            string
	inputs         []int
	output         int
	requests       int
	concurrency    int
	timeout        time.Duration
}

func main() {
	var o options
	var inputs string
	flag.StringVar(&o.namespace, "namespace", "", "namespace of the build pod (default: the namespace of this pod)")
	flag.StringVar(&o.pod, "pod", "", "the build pod, with the RuntimeClass kybernate and kybernate.io/keep-image: \"true\"")
	flag.IntVar(&o.port, "port", 8000, "port of the server in the pod")
	flag.StringVar(&o.url, "url", "", "base URL of the server, instead of the pod's IP and --port")
	flag.StringVar(&inputs, "input-tokens", "128,1024,4096", "comma-separated approximate prompt lengths to warm up")
	flag.IntVar(&o.output, "output-tokens", 64, "tokens to generate per warm-up request")
	flag.IntVar(&o.requests, "requests", 16, "warm-up requests per prompt length")
	flag.IntVar(&o.concurrency, "concurrency", 8, "warm-up requests at the same time")
	flag.DurationVar(&o.timeout, "timeout", 30*time.Minute, "how long the whole build may take")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	for _, s := range strings.Split(inputs, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n <= 0 {
			log.Error("invalid --input-tokens", "value", s)
			os.Exit(2)
		}
		o.inputs = append(o.inputs, n)
	}
	if o.namespace == "" {
		if b, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
			o.namespace = strings.TrimSpace(string(b))
		}
	}
	if o.pod == "" || o.namespace == "" {
		log.Error("--pod and --namespace are needed")
		os.Exit(2)
	}
	if err := run(log, o); err != nil {
		log.Error("build failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, o options) error {
	ctx, cancel := context.WithTimeout(context.Background(), o.timeout)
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
	b := &builder{Client: c, Log: log, HTTP: &http.Client{}, Poll: 2 * time.Second, opts: o}
	return b.build(ctx)
}

type builder struct {
	Client client.Client
	Log    *slog.Logger
	HTTP   *http.Client
	Poll   time.Duration
	opts   options
}

func (b *builder) build(ctx context.Context) error {
	key := types.NamespacedName{Namespace: b.opts.namespace, Name: b.opts.pod}
	pod, err := b.waitReady(ctx, key)
	if err != nil {
		return err
	}
	if pod.Annotations["kybernate.io/keep-image"] != "true" {
		return fmt.Errorf("pod %s needs the annotation kybernate.io/keep-image: \"true\", or its image is deleted with it", key)
	}
	base := b.opts.url
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", pod.Status.PodIP, b.opts.port)
	}
	model, err := b.model(ctx, base)
	if err != nil {
		return err
	}
	start := time.Now()
	for _, n := range b.opts.inputs {
		if err := b.warmUp(ctx, base, model, n); err != nil {
			return err
		}
	}
	b.Log.Info("warm-up done", "seconds", int(time.Since(start).Seconds()))
	if err := b.waitIdle(ctx, base); err != nil {
		return err
	}
	return b.toDisk(ctx, key)
}

func (b *builder) waitReady(ctx context.Context, key types.NamespacedName) (*corev1.Pod, error) {
	for {
		pod := &corev1.Pod{}
		if err := b.Client.Get(ctx, key, pod); err == nil {
			for _, c := range pod.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					b.Log.Info("pod ready", "pod", key.String(), "ip", pod.Status.PodIP)
					return pod, nil
				}
			}
		}
		if err := sleep(ctx, b.Poll); err != nil {
			return nil, fmt.Errorf("waiting for pod %s to be ready: %w", key, err)
		}
	}
}

// model returns the first model the server serves.
func (b *builder) model(ctx context.Context, base string) (string, error) {
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := b.get(ctx, base+"/v1/models", &resp); err != nil {
		return "", err
	}
	if len(resp.Data) == 0 {
		return "", errors.New("the server lists no model")
	}
	return resp.Data[0].ID, nil
}

// warmUp sends synthetic requests of about n prompt tokens, concurrently.
func (b *builder) warmUp(ctx context.Context, base, model string, n int) error {
	prompt := strings.TrimSpace(strings.Repeat("Kybernate warms up the server. ", n/6+1))
	body, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": b.opts.output, "temperature": 0,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, b.opts.requests)
	sem := make(chan struct{}, max(1, b.opts.concurrency))
	for range b.opts.requests {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			errs <- b.post(ctx, base+"/v1/chat/completions", body)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			return fmt.Errorf("warm-up with about %d prompt tokens: %w", n, err)
		}
	}
	b.Log.Info("warmed up", "promptTokens", n, "requests", b.opts.requests, "seconds", time.Since(start).Round(time.Second).Seconds())
	return nil
}

// waitIdle waits until the server reports no running or waiting request.
// Servers without vLLM's metrics are taken as idle.
func (b *builder) waitIdle(ctx context.Context, base string) error {
	for {
		busy, ok, err := b.inFlight(ctx, base)
		if err != nil || !ok || busy == 0 {
			return nil
		}
		b.Log.Info("waiting for requests to finish", "requests", busy)
		if err := sleep(ctx, b.Poll); err != nil {
			return err
		}
	}
}

func (b *builder) inFlight(ctx context.Context, base string) (float64, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metrics", nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = resp.Body.Close() }()
	var total float64
	found := false
	s := bufio.NewScanner(resp.Body)
	for s.Scan() {
		line := s.Text()
		if !strings.HasPrefix(line, "vllm:num_requests_running") && !strings.HasPrefix(line, "vllm:num_requests_waiting") {
			continue
		}
		f := strings.Fields(line)
		if v, err := strconv.ParseFloat(f[len(f)-1], 64); err == nil {
			total += v
			found = true
		}
	}
	return total, found, s.Err()
}

func (b *builder) toDisk(ctx context.Context, key types.NamespacedName) error {
	w := &v1alpha1.GPUWorkload{}
	if err := b.Client.Get(ctx, key, w); err != nil {
		return fmt.Errorf("reading the GPUWorkload of %s: %w", key, err)
	}
	patch := client.MergeFrom(w.DeepCopy())
	w.Spec.State = v1alpha1.WorkloadDisk
	if err := b.Client.Patch(ctx, w, patch); err != nil {
		return fmt.Errorf("writing %s to disk: %w", key, err)
	}
	b.Log.Info("writing the workload to disk", "workload", key.String())
	for {
		if err := b.Client.Get(ctx, key, w); err == nil {
			switch w.Status.Phase {
			case v1alpha1.PhaseDisk:
				b.Log.Info("image written", "image", w.Status.Image, "suspendSeconds", w.Status.LastSuspendSeconds, "parkSeconds", w.Status.LastParkSeconds)
				return nil
			case v1alpha1.PhaseFailed:
				return fmt.Errorf("writing to disk failed: %s", w.Status.Message)
			case v1alpha1.PhaseRunning, v1alpha1.PhaseSuspended:
				if w.Status.Message != "" {
					return fmt.Errorf("writing to disk failed: %s", w.Status.Message)
				}
			}
		}
		if err := sleep(ctx, b.Poll); err != nil {
			return fmt.Errorf("waiting for the image: %w", err)
		}
	}
}

func (b *builder) get(ctx context.Context, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(into)
}

func (b *builder) post(ctx context.Context, url string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST %s: %s: %s", url, resp.Status, strings.TrimSpace(string(msg)))
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
