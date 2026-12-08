// Command kybernate-gateway serves an OpenAI-compatible API for the Models
// of a cluster and starts their replicas on demand. It builds the images of
// the models, keeps the standbys the planner wants and ends idle replicas.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	crmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/build"
	"github.com/kybernate/kybernate/internal/gateway"
	"github.com/kybernate/kybernate/internal/gateway/metrics"
	"github.com/kybernate/kybernate/internal/gateway/router"
	"github.com/kybernate/kybernate/internal/planner"
	"github.com/kybernate/kybernate/internal/registry"
	"github.com/kybernate/kybernate/internal/version"
)

func main() {
	var (
		listen, metricsAddr, probeAddr string
		maxBody, maxBodyInFlight       int64
		defaultBudget                  string
		planInterval, drainTimeout     time.Duration
		readyTimeout                   time.Duration
		leaderElection                 bool
		leaderNamespace                string
		debug                          bool
		maxBuilds                      int
		reg                            registry.Config
		shortNames                     string
		requireKeys                    bool
		netpol                         bool
		netpolLabels, netpolFrom       string
	)
	flag.StringVar(&listen, "listen", ":8080", "address of the OpenAI-compatible API")
	flag.StringVar(&metricsAddr, "metrics-listen", ":9090", "address of the Prometheus metrics")
	flag.StringVar(&probeAddr, "health-listen", ":8081", "address of the health probes")
	flag.Int64Var(&maxBody, "max-body-bytes", 64<<20, "largest request body, for example audio uploads")
	flag.Int64Var(&maxBodyInFlight, "max-body-bytes-in-flight", 192<<20, "request bodies the gateway holds at once; beyond it requests get 429")
	flag.StringVar(&defaultBudget, "default-ram-budget", "", "host memory for standbys and cached images on nodes whose agent reports no RAM budget, for example 100Gi or 30% of each node's host memory")
	flag.DurationVar(&planInterval, "plan-interval", time.Minute, "interval of the standby planner")
	flag.DurationVar(&drainTimeout, "drain-timeout", 10*time.Minute, "how long a replica may finish its requests before it ends for another model")
	flag.DurationVar(&readyTimeout, "ready-timeout", 15*time.Minute, "how long a replica may take to become ready")
	flag.IntVar(&maxBuilds, "max-builds", 2, "builds of model images that run at the same time in the cluster; 0 means no limit")
	flag.BoolVar(&leaderElection, "leader-elect", true, "run only one active gateway at a time")
	flag.StringVar(&leaderNamespace, "leader-election-namespace", "", "namespace of the leader election lease (default: the gateway's)")
	flag.BoolVar(&debug, "debug", false, "log debug messages")
	flag.StringVar(&reg.Repository, "registry", "", "OCI repository with the images of models, such as registry.example.com/kybernate; empty turns it off")
	flag.BoolVar(&reg.PlainHTTP, "registry-plain-http", false, "talk HTTP to the registry, for test registries")
	flag.StringVar(&reg.CredentialsFile, "registry-credentials", "", "Docker config.json with the credentials of the registry")
	flag.StringVar(&reg.CAFile, "registry-ca", "", "PEM file with extra CA certificates of the registry")
	flag.StringVar(&shortNames, "short-names-from", "*", "comma-separated namespaces whose models also serve their names without the namespace; * allows all, empty none")
	flag.BoolVar(&requireKeys, "require-api-keys", false, "refuse requests for models without API keys")
	flag.BoolVar(&netpol, "network-policy", false, "keep a NetworkPolicy in every namespace with Models that lets only the gateway reach their pods")
	flag.StringVar(&netpolLabels, "network-policy-gateway-labels", "", "labels of the gateway's pods for the NetworkPolicy, as key=value,…")
	flag.StringVar(&netpolFrom, "network-policy-from", "", "further peers that may reach the pods of models, as a JSON list of NetworkPolicyPeer")
	flag.Parse()

	level := slog.LevelInfo
	if debug {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level}))
	ctrl.SetLogger(logr.FromSlogHandler(log.Handler()))
	log.Info("starting the Kybernate gateway", "version", version.Version, "commit", version.Commit)

	budget, budgetPercent, err := parseBudget(defaultBudget)
	if err != nil {
		log.Error("invalid --default-ram-budget", "value", defaultBudget, "error", err)
		os.Exit(2)
	}
	if err := run(log, options{
		listen: listen, metrics: metricsAddr, probe: probeAddr, maxBody: maxBody, maxBodyInFlight: maxBodyInFlight, budget: budget, budgetPercent: budgetPercent,
		planInterval: planInterval, drainTimeout: drainTimeout, readyTimeout: readyTimeout,
		leaderElection: leaderElection, leaderNamespace: leaderNamespace, maxBuilds: maxBuilds, registry: reg,
		shortNames: shortNames, requireKeys: requireKeys,
		netpol: netpol, netpolLabels: netpolLabels, netpolFrom: netpolFrom,
	}); err != nil {
		log.Error("the gateway failed", "error", err)
		os.Exit(1)
	}
}

type options struct {
	listen, metrics, probe     string
	maxBody, budget            int64
	maxBodyInFlight            int64
	budgetPercent              float64
	planInterval, drainTimeout time.Duration
	readyTimeout               time.Duration
	leaderElection             bool
	leaderNamespace            string
	maxBuilds                  int
	registry                   registry.Config
	shortNames                 string
	requireKeys                bool
	netpol                     bool
	netpolLabels, netpolFrom   string
}

func run(log *slog.Logger, o options) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = v1alpha1.AddToScheme(scheme)
	cfg, err := ctrl.GetConfig()
	if err != nil {
		return err
	}
	mgr, err := ctrl.NewManager(cfg, manager.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: o.metrics},
		HealthProbeBindAddress:  o.probe,
		LeaderElection:          o.leaderElection,
		LeaderElectionID:        "kybernate-gateway",
		LeaderElectionNamespace: o.leaderNamespace,
		// The routing state lives in memory; a new leader takes over at once.
		LeaderElectionReleaseOnCancel: true,
		// Losing the lease ends the gateway and its queues. Writing images can
		// slow etcd down for seconds when it shares a disk with them; ride
		// that out rather than restart.
		LeaseDuration: ptr(60 * time.Second),
		RenewDeadline: ptr(45 * time.Second),
		RetryPeriod:   ptr(5 * time.Second),
	})
	if err != nil {
		return err
	}
	// Free slots of a node are counted from its pods.
	if err := mgr.GetFieldIndexer().IndexField(ctx, &corev1.Pod{}, "spec.nodeName", func(o client.Object) []string {
		return []string{o.(*corev1.Pod).Spec.NodeName}
	}); err != nil {
		return err
	}
	metrics := metrics.New(crmetrics.Registry)
	router := router.New()
	router.ShortNames, router.RequireKeys = namespaceFilter(o.shortNames), o.requireKeys
	act := &gateway.Activator{
		Client: mgr.GetClient(), Router: router, Log: log.With("component", "activator"), Metrics: metrics,
		DrainTimeout: o.drainTimeout, ReadyTimeout: o.readyTimeout, MaxBuilds: o.maxBuilds,
	}
	ctl := &gateway.Controller{
		Client: mgr.GetClient(), Router: router, Activator: act, Log: log.With("component", "controller"),
		Builder: &build.Builder{Client: mgr.GetClient(), Log: log.With("component", "build"), HTTP: &http.Client{Timeout: 15 * time.Minute}, Poll: 2 * time.Second},
	}
	if o.netpol {
		pol, err := modelPolicy(o)
		if err != nil {
			return err
		}
		ctl.ModelPolicy = pol
	}
	reg, err := registry.New(o.registry)
	if err != nil {
		return fmt.Errorf("--registry: %w", err)
	}
	if reg != nil {
		ctl.Registry = reg
		act.Fetchable, act.Fetching = ctl.Fetchable, ctl.Fetching
		log.Info("registry enabled", "repository", reg.Repository())
	}
	if err := ctl.SetupWithManager(ctx, mgr); err != nil {
		return err
	}
	pl := &gateway.Planner{
		Client: mgr.GetClient(), Router: router, Log: log.With("component", "planner"),
		Settings: planner.DefaultSettings, Interval: o.planInterval, DefaultBudget: o.budget, DefaultBudgetPercent: o.budgetPercent,
		OnPlan: ctl.Poke, Readiness: act.Readiness,
	}
	act.OnStarted = func(key types.NamespacedName) { go pl.RefreshReadiness(ctx, key) }
	if err := mgr.Add(pl); err != nil {
		return err
	}
	srv := &http.Server{
		Addr:              o.listen,
		Handler:           gateway.Handler(router, log.With("component", "proxy"), metrics, o.maxBody, o.maxBodyInFlight),
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	if err := mgr.Add(&httpServer{srv: srv, log: log}); err != nil {
		return err
	}
	_ = mgr.AddHealthzCheck("ping", healthz.Ping)
	_ = mgr.AddReadyzCheck("ping", healthz.Ping)
	return mgr.Start(ctx)
}

// httpServer runs the proxy while this gateway is the leader.
type httpServer struct {
	srv *http.Server
	log *slog.Logger
}

func (h *httpServer) Start(ctx context.Context) error {
	errs := make(chan error, 1)
	go func() { errs <- h.srv.ListenAndServe() }()
	h.log.Info("serving the OpenAI-compatible API", "address", h.srv.Addr)
	select {
	case err := <-errs:
		return err
	case <-ctx.Done():
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := h.srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func (h *httpServer) NeedLeaderElection() bool { return true }

func ptr[T any](v T) *T { return &v }

// parseBudget parses a quantity such as 100Gi or a percentage such as 30%.
func parseBudget(s string) (bytes int64, percent float64, err error) {
	if s == "" {
		return 0, 0, nil
	}
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		p, err := strconv.ParseFloat(pct, 64)
		if err != nil || p <= 0 || p > 100 {
			return 0, 0, fmt.Errorf("%q is not a percentage between 0 and 100", s)
		}
		return 0, p, nil
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, 0, err
	}
	return q.Value(), 0, nil
}

// namespaceFilter turns a comma-separated list of namespaces into a filter:
// * allows all, an empty list none.
func namespaceFilter(list string) func(string) bool {
	allowed := map[string]bool{}
	for _, n := range strings.Split(list, ",") {
		if n = strings.TrimSpace(n); n == "*" {
			return nil
		} else if n != "" {
			allowed[n] = true
		}
	}
	return func(ns string) bool { return allowed[ns] }
}

// modelPolicy is the NetworkPolicy of the models from the flags.
func modelPolicy(o options) (*gateway.ModelPolicy, error) {
	if o.leaderNamespace == "" {
		return nil, errors.New("--network-policy needs --leader-election-namespace, the gateway's namespace")
	}
	labels := map[string]string{}
	for _, kv := range strings.Split(o.netpolLabels, ",") {
		if k, v, ok := strings.Cut(strings.TrimSpace(kv), "="); ok && k != "" {
			labels[k] = v
		}
	}
	if len(labels) == 0 {
		return nil, errors.New("--network-policy needs --network-policy-gateway-labels")
	}
	pol := &gateway.ModelPolicy{Namespace: o.leaderNamespace, Labels: labels}
	if o.netpolFrom != "" {
		if err := json.Unmarshal([]byte(o.netpolFrom), &pol.From); err != nil {
			return nil, fmt.Errorf("--network-policy-from: %w", err)
		}
	}
	return pol, nil
}
