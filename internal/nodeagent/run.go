package nodeagent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/agent"
	"github.com/kybernate/kybernate/internal/allocation"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/containerd"
	"github.com/kybernate/kybernate/internal/deviceplugin"
	"github.com/kybernate/kybernate/internal/inventory"
	"github.com/kybernate/kybernate/internal/lease"
	"github.com/kybernate/kybernate/internal/profile"
	"github.com/kybernate/kybernate/internal/registry"
	"github.com/kybernate/kybernate/internal/runtimecheck"
	"github.com/kybernate/kybernate/internal/version"
	"github.com/kybernate/kybernate/internal/workload"
)

// Run runs the node agent until ctx ends or a part of it fails.
func Run(ctx context.Context, log *slog.Logger, c Config) error {
	if err := c.Validate(); err != nil {
		return err
	}
	nodeName := c.NodeName

	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		return err
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return err
	}
	restConfig, err := config.GetConfig()
	if err != nil {
		return fmt.Errorf("loading the Kubernetes configuration: %w", err)
	}
	kc, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("creating the Kubernetes client: %w", err)
	}
	// The pods of this node, for the NRI handlers, which must not wait for
	// a slow API server.
	podCache, err := cache.New(restConfig, cache.Options{Scheme: scheme, ByObject: map[client.Object]cache.ByObject{
		&corev1.Pod{}: {Field: fields.OneTermEqualSelector("spec.nodeName", nodeName)},
	}})
	if err != nil {
		return fmt.Errorf("creating the pod cache: %w", err)
	}

	resourceNames := strings.Split(c.GPUResources, ",")
	strategy := deviceplugin.Strategy(c.DeviceStrategy)
	a := &agent.Agent{
		Client: kc,
		Source: inventory.NVML{},
		Allocations: allocation.PodResources{
			Socket:        c.PodResourcesSocket,
			ResourceNames: resourceNames,
		},
		ResourceNames:   resourceNames,
		NodeName:        nodeName,
		Interval:        c.Interval,
		PendingInterval: c.PendingInterval,
		Log:             log,
	}
	var plugin *deviceplugin.Plugin
	if c.DevicePlugin {
		plugin = deviceplugin.New(log)
		plugin.Dir = c.DevicePluginDir
		plugin.ResourceName = c.DeviceResource
		plugin.Strategy = strategy
		plugin.CDIKind = c.CDIKind
		plugin.OnStateChange = a.Trigger
		a.Devices = plugin
		a.PluginState = plugin.State
		if strategy == deviceplugin.StrategyCDI {
			a.CDI = &agent.CDISpecs{Dirs: strings.Split(c.CDISpecDirs, ","), Kind: c.CDIKind}
		}
	}

	var workloads *workload.Manager
	var slots *deviceplugin.Plugin
	if c.Leases {
		memInfo := filepath.Join(c.ProcRoot, "meminfo")
		ramBudget, err := parseBudget(c.RAMBudget, func() (int64, error) {
			total, _, err := workload.HostMemory(memInfo)
			return total, err
		})
		if err != nil {
			return fmt.Errorf("--ram-budget: %w", err)
		}
		diskCapacity := func() (int64, error) {
			capacity, _, err := workload.DiskSpace(c.ImageDir)
			return capacity, err
		}
		diskBudget, err := parseBudget(c.DiskBudget, diskCapacity)
		if err != nil {
			return fmt.Errorf("--disk-budget: %w", err)
		}
		namespaceBudget, err := parseBudget(c.NamespaceDiskBudget, diskCapacity)
		if err != nil {
			return fmt.Errorf("--disk-budget-per-namespace: %w", err)
		}
		leases := lease.NewManager()
		leases.OnChange = a.Trigger
		workloads = &workload.Manager{
			Client:              kc,
			NodeName:            nodeName,
			Pods:                podCache,
			RuntimeClass:        c.RuntimeClass,
			ResourceName:        c.LeaseResource,
			CDIKind:             c.CDIKind,
			Leases:              leases,
			Tool:                checkpointer(log, c),
			LaunchJob:           launchJobPath(c),
			Launcher:            hostLauncherPath(c.HostLauncher),
			RAMBudget:           ramBudget,
			DiskBudget:          diskBudget,
			NamespaceDiskBudget: namespaceBudget,
			MemInfo:             memInfo,
			Procs:               checkpoint.Procfs{Root: c.ProcRoot},
			GPUUsers:            inventory.NVML{}.Processes,
			Log:                 log,
			OnChange:            a.Trigger,
		}
		slots = deviceplugin.New(log)
		slots.Dir = c.DevicePluginDir
		slots.ResourceName = c.LeaseResource
		slots.Endpoint = "kybernate-slots.sock"
		slots.Strategy = deviceplugin.StrategyNone
		slots.CountAnnotation = workload.AnnotationGPUCount
		slots.Conflicts = nil
		a.Leases = leases
		a.Workloads = workloads
		if c.ContainerdSocket != "" && c.ImageDir != "" {
			tasks, err := containerd.Dial(c.ContainerdSocket, containerd.DefaultNamespace)
			if err != nil {
				return err
			}
			defer func() { _ = tasks.Close() }()
			if err := workload.MarkImageDir(c.ImageDir); err != nil {
				return fmt.Errorf("marking the image directory %s for the shim: %w", c.ImageDir, err)
			}
			workloads.Parker, workloads.ImageDir, workloads.ShimHandler = tasks, c.ImageDir, c.ShimHandler
			log.Info("disk tier enabled", "images", c.ImageDir, "containerd", c.ContainerdSocket)
		}
		want := runtimecheck.Want{CDI: strategy == deviceplugin.StrategyCDI}
		if workloads.ImageDir != "" {
			want.Handler = c.ShimHandler
		}
		a.Runtime = func(ctx context.Context) []string {
			var problems []string
			if ok, why := workloads.NRIState(); !ok {
				problems = append(problems, why)
			}
			if c.ContainerdSocket != "" {
				st, err := runtimecheck.Query(ctx, c.ContainerdSocket)
				if err != nil {
					problems = append(problems, err.Error())
				} else {
					problems = append(problems, runtimecheck.Problems(st, want)...)
				}
			}
			return problems
		}
		a.Profile = &profile.Reader{Proc: c.ProcRoot, CUDACheckpoint: c.CUDACheckpoint}
		workloads.Profile = a.CurrentProfile
		if workloads.ImageDir != "" {
			reg, err := registry.New(c.Registry)
			if err != nil {
				return fmt.Errorf("--registry: %w", err)
			}
			if reg != nil {
				workloads.Registry = reg
				log.Info("registry enabled", "repository", reg.Repository())
			}
		}
		a.Inventory = workloads
		a.Tiers = workloads
		a.Slots = slots
		a.SlotsPerGPU = c.SlotsPerGPU
	}

	if _, err := podCache.GetInformer(ctx, &corev1.Pod{}); err != nil {
		return fmt.Errorf("watching the pods of the node: %w", err)
	}
	go func() {
		if err := podCache.Start(ctx); err != nil {
			log.Warn("the pod cache stopped", "error", err)
		}
	}()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !a.Ready() {
			http.Error(w, "GPU inventory not published yet", http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	})
	server := &http.Server{Addr: c.HealthAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	errs := make(chan error, 6)
	go func() { errs <- server.ListenAndServe() }()
	go func() { errs <- a.Run(ctx) }()
	if plugin != nil {
		go func() { errs <- plugin.Run(ctx) }()
	}
	if workloads != nil {
		go func() { errs <- slots.Run(ctx) }()
		go func() { errs <- workloads.RunNRI(ctx, c.NRISocket) }()
		go func() { errs <- workloads.Run(ctx) }()
		if workloads.ImageDir != "" {
			go workloads.RunImagePruner(ctx, workload.PruneInterval)
			workloads.StartTransfers()
		}
	}

	log.Info("node agent started", "version", version.Version, "commit", version.Commit, "node", nodeName,
		"interval", c.Interval.String(), "podResourcesSocket", c.PodResourcesSocket, "gpuResources", resourceNames,
		"devicePlugin", c.DevicePlugin, "leases", c.Leases)

	select {
	case <-ctx.Done():
	case err := <-errs:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}

	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	log.Info("node agent stopping")
	return server.Shutdown(shutdown)
}
