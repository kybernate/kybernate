// Package build turns a running inference server into an image on its
// node's disk:
//
//  1. It waits until the build pod is ready.
//  2. It warms the server up with synthetic requests of the configured input
//     lengths and concurrency, so that kernels are compiled and CUDA graphs
//     captured for them.
//  3. It waits until the server has no request running or waiting.
//  4. It sets the pod's GPUWorkload to Disk and waits until the image is
//     written.
//
// The server must speak the OpenAI chat API, as vLLM does, unless the
// warm-up is skipped.
package build

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// Limits of the warm-up, the same as those of the Model's API. They keep a
// build from taking the memory of the gateway, which runs it.
const (
	MaxInputTokens  = 1 << 20
	maxOutputTokens = 1 << 20
	maxRequests     = 10000
	maxConcurrency  = 1024
)

// connectionsClosed is how long the server gets to close the connections of
// the warm-up before its image is written.
const connectionsClosed = 2 * time.Second

// Builder turns a running inference server into an image on its node's
// disk. Its requests close their connections, so that the image holds no
// connection to the builder.
type Builder struct {
	Client client.Client
	Log    *slog.Logger
	HTTP   *http.Client
	// Poll is the interval of status checks.
	Poll time.Duration
}

// Options describe one build.
type Options struct {
	// Namespace and Pod of the build pod.
	Namespace, Pod string
	// Port of the server in the pod.
	Port int
	// URL is the base URL of the server, instead of the pod's IP and Port.
	URL string
	// Inputs are the approximate prompt lengths to warm up.
	Inputs []int
	// Output is the number of tokens generated per warm-up request.
	Output int
	// Requests per prompt length and Concurrency of the warm-up.
	Requests, Concurrency int
	// SkipWarmUp writes the image as soon as the pod is ready.
	SkipWarmUp bool
}

// Result tells how the build went.
type Result struct {
	// Image is the name of the image.
	Image string
	// Resumed reports that an earlier build had asked for the image already.
	Resumed bool
	// WarmUp is the duration of the warm-up.
	WarmUp time.Duration
	// SuspendSeconds and ParkSeconds as reported by the GPUWorkload.
	SuspendSeconds, ParkSeconds string
}

// Build waits until the build pod is ready, warms the server up, waits until
// it is idle and writes it to disk. The pod must carry
// kybernate.io/keep-image: "true".
func (b *Builder) Build(ctx context.Context, o Options) (res Result, err error) {
	// The gateway serves all models; a build must not end it.
	defer func() {
		if p := recover(); p != nil {
			b.Log.Error("build panicked", "pod", o.Namespace+"/"+o.Pod, "panic", p, "stack", string(debug.Stack()))
			err = errors.New("the build failed with an internal error, see the log")
		}
	}()
	key := types.NamespacedName{Namespace: o.Namespace, Name: o.Pod}
	// A build that was interrupted, for example by a restart of the gateway,
	// may have asked for the image already. The pod does not become ready
	// again then.
	if asked, err := b.askedForImage(ctx, key); err != nil {
		return res, err
	} else if asked {
		b.Log.Info("the image was asked for already", "pod", key.String())
		res, err = b.finish(ctx, key)
		res.Resumed = true
		return res, err
	}
	pod, err := b.waitReady(ctx, key)
	if err != nil {
		return res, err
	}
	if pod.Annotations["kybernate.io/keep-image"] != "true" {
		return res, fmt.Errorf("pod %s needs the annotation kybernate.io/keep-image: \"true\", or its image is deleted with it", key)
	}
	base := o.URL
	if base == "" {
		base = fmt.Sprintf("http://%s:%d", pod.Status.PodIP, o.Port)
	}
	if !o.SkipWarmUp {
		model, err := b.model(ctx, base)
		if err != nil {
			return res, err
		}
		start := time.Now()
		for _, n := range o.Inputs {
			if err := b.warmUp(ctx, base, model, n, o); err != nil {
				return res, err
			}
		}
		res.WarmUp = time.Since(start)
		b.Log.Info("warm-up done", "pod", key.String(), "seconds", int(res.WarmUp.Seconds()))
		if err := b.waitIdle(ctx, base); err != nil {
			return res, err
		}
	}
	// The image keeps the server's TCP connections. A connection to this
	// builder would refer to the build pod's address, which no other pod
	// can take over, so none may stay open.
	b.HTTP.CloseIdleConnections()
	if err := sleep(ctx, connectionsClosed); err != nil {
		return res, err
	}
	warmUp := res.WarmUp
	res, err = b.finish(ctx, key)
	res.WarmUp = warmUp
	return res, err
}

// askedForImage reports whether the workload of the pod is being written to
// disk, or was, by an earlier build.
func (b *Builder) askedForImage(ctx context.Context, key types.NamespacedName) (bool, error) {
	pod, w := &corev1.Pod{}, &v1alpha1.GPUWorkload{}
	if err := b.Client.Get(ctx, key, pod); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if err := b.Client.Get(ctx, key, w); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	// The GPUWorkload of an earlier pod of the same name may still exist.
	for _, o := range w.OwnerReferences {
		if o.Kind == "Pod" && o.UID != pod.UID {
			return false, nil
		}
	}
	return w.Spec.State == v1alpha1.WorkloadDisk && pod.Annotations["kybernate.io/keep-image"] == "true", nil
}

// finish writes the image.
func (b *Builder) finish(ctx context.Context, key types.NamespacedName) (res Result, err error) {
	w, err := b.toDisk(ctx, key)
	if err != nil {
		return res, err
	}
	res.Image, res.SuspendSeconds, res.ParkSeconds = w.Status.Image, w.Status.LastSuspendSeconds, w.Status.LastParkSeconds
	return res, nil
}

func (b *Builder) waitReady(ctx context.Context, key types.NamespacedName) (*corev1.Pod, error) {
	for {
		pod := &corev1.Pod{}
		if err := b.Client.Get(ctx, key, pod); err == nil {
			for _, c := range pod.Status.Conditions {
				if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
					b.Log.Info("pod ready", "pod", key.String(), "ip", pod.Status.PodIP)
					return pod, nil
				}
			}
			if pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded {
				return nil, fmt.Errorf("pod %s ended before it was ready: %s", key, pod.Status.Phase)
			}
			if pod.DeletionTimestamp != nil {
				return nil, fmt.Errorf("pod %s was deleted before it was ready", key)
			}
		}
		if err := sleep(ctx, b.Poll); err != nil {
			return nil, fmt.Errorf("waiting for pod %s to be ready: %w", key, err)
		}
	}
}

// model returns the first model the server serves.
func (b *Builder) model(ctx context.Context, base string) (string, error) {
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
func (b *Builder) warmUp(ctx context.Context, base, model string, n int, o Options) error {
	n = min(max(n, 1), MaxInputTokens)
	o.Output = min(max(o.Output, 1), maxOutputTokens)
	o.Requests = min(max(o.Requests, 1), maxRequests)
	o.Concurrency = min(max(o.Concurrency, 1), maxConcurrency)
	prompt := strings.TrimSpace(strings.Repeat("Kybernate warms up the server. ", n/6+1))
	body, _ := json.Marshal(map[string]any{
		"model": model, "max_tokens": o.Output, "temperature": 0,
		"messages": []map[string]string{{"role": "user", "content": prompt}},
	})
	start := time.Now()
	var wg sync.WaitGroup
	errs := make(chan error, o.Requests)
	sem := make(chan struct{}, o.Concurrency)
	for range o.Requests {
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
	b.Log.Info("warmed up", "promptTokens", n, "requests", o.Requests, "seconds", time.Since(start).Round(time.Second).Seconds())
	return nil
}

// waitIdle waits until the server reports no running or waiting request.
// Servers without vLLM's metrics are taken as idle.
func (b *Builder) waitIdle(ctx context.Context, base string) error {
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

func (b *Builder) inFlight(ctx context.Context, base string) (float64, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/metrics", nil)
	if err != nil {
		return 0, false, err
	}
	req.Close = true
	resp, err := b.do(req)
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

func (b *Builder) toDisk(ctx context.Context, key types.NamespacedName) (*v1alpha1.GPUWorkload, error) {
	w := &v1alpha1.GPUWorkload{}
	if err := b.Client.Get(ctx, key, w); err != nil {
		return nil, fmt.Errorf("reading the GPUWorkload of %s: %w", key, err)
	}
	patch := client.MergeFrom(w.DeepCopy())
	w.Spec.State = v1alpha1.WorkloadDisk
	// The API server may time out for a moment, for example when etcd
	// shares its disk with the image being written.
	err := retry.OnError(wait.Backoff{Steps: 6, Duration: 500 * time.Millisecond, Factor: 2, Jitter: 0.1}, func(err error) bool {
		return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
			apierrors.IsServiceUnavailable(err) || apierrors.IsInternalError(err) || strings.Contains(err.Error(), "request timed out")
	}, func() error { return b.Client.Patch(ctx, w, patch) })
	if err != nil {
		return nil, fmt.Errorf("writing %s to disk: %w", key, err)
	}
	b.Log.Info("writing the workload to disk", "workload", key.String())
	for {
		if err := b.Client.Get(ctx, key, w); err == nil {
			switch w.Status.Phase {
			case v1alpha1.PhaseDisk:
				b.Log.Info("image written", "image", w.Status.Image, "suspendSeconds", w.Status.LastSuspendSeconds, "parkSeconds", w.Status.LastParkSeconds)
				return w, nil
			case v1alpha1.PhaseFailed:
				return nil, fmt.Errorf("writing to disk failed: %s", w.Status.Message)
			case v1alpha1.PhaseRunning, v1alpha1.PhaseSuspended:
				if w.Status.Message != "" {
					return nil, fmt.Errorf("writing to disk failed: %s", w.Status.Message)
				}
			}
		}
		if err := sleep(ctx, b.Poll); err != nil {
			return nil, fmt.Errorf("waiting for the image: %w", err)
		}
	}
}

func (b *Builder) get(ctx context.Context, url string, into any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Close = true
	resp, err := b.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %d %s", url, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	// The build pod answers; it runs the image of the model's owner.
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(into)
}

func (b *Builder) post(ctx context.Context, url string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Close = true
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if resp.StatusCode != http.StatusOK {
		// The answer goes to the log only: the error ends up in the status
		// of the Model.
		b.Log.Warn("the server refused a warm-up request", "url", url, "status", resp.StatusCode, "answer", strings.TrimSpace(string(msg)))
		return fmt.Errorf("POST %s: %d %s", url, resp.StatusCode, http.StatusText(resp.StatusCode))
	}
	return nil
}

// do sends a request to the server without following redirects: the owner of
// the model controls the server and must not steer the gateway to other
// addresses.
func (b *Builder) do(req *http.Request) (*http.Response, error) {
	c := *b.HTTP
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return c.Do(req)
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
