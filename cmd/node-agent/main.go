// Command node-agent runs on every GPU node. It collects the GPU inventory
// through NVML and the GPU allocations through the kubelet's PodResources API
// and publishes both as the GPUNode resource of its node.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/fields"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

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
	"github.com/kybernate/kybernate/internal/version"
	"github.com/kybernate/kybernate/internal/workload"
)

type options struct {
	healthAddr         string
	interval           time.Duration
	pendingInterval    time.Duration
	podResourcesSocket string
	gpuResources       string
	devicePlugin       bool
	devicePluginDir    string
	deviceResource     string
	deviceStrategy     string
	cdiKind            string
	cdiSpecDirs        string
	leases             bool
	runtimeClass       string
	leaseResource      string
	slotsPerGPU        int
	nriSocket          string
	cudaCheckpoint     string
	hostCudaCheckpoint string
	hostLauncher       string
	launchJob          bool
	containerdSocket   string
	shimHandler        string
	imageDir           string
	ramBudget          string
	diskBudget         string
	checkpointTimeout  time.Duration
	procRoot           string
	registry           registry.Config
}

func main() {
	var o options
	flag.StringVar(&o.healthAddr, "health-addr", ":8081", "address of the health endpoints /healthz and /readyz")
	flag.DurationVar(&o.interval, "interval", time.Minute, "how often the GPU inventory is refreshed")
	flag.DurationVar(&o.pendingInterval, "pending-interval", agent.DefaultPendingInterval, "how often the inventory is refreshed while a reserved GPU waits for its release")
	flag.StringVar(&o.podResourcesSocket, "pod-resources-socket", allocation.DefaultSocket, "path of the kubelet's PodResources socket")
	flag.StringVar(&o.gpuResources, "gpu-resources", strings.Join(allocation.DefaultResourceNames, ","), "comma-separated device plugin resources that allocate GPUs")
	flag.BoolVar(&o.devicePlugin, "device-plugin", false, "offer the GPUs to the kubelet as a device plugin and keep reserved GPUs away from regular pods; replaces the NVIDIA device plugin")
	flag.StringVar(&o.devicePluginDir, "device-plugin-dir", deviceplugin.DefaultDir, "the kubelet's device plugin directory")
	flag.StringVar(&o.deviceResource, "device-plugin-resource", deviceplugin.DefaultResourceName, "resource name the device plugin offers the GPUs as")
	flag.StringVar(&o.deviceStrategy, "device-list-strategy", string(deviceplugin.StrategyEnvVar), "how GPUs are handed to containers: envvar (NVIDIA_VISIBLE_DEVICES, needs the NVIDIA runtime) or cdi")
	flag.StringVar(&o.cdiKind, "cdi-kind", deviceplugin.DefaultCDIKind, "CDI device kind of the GPUs, used with --device-list-strategy=cdi")
	flag.StringVar(&o.cdiSpecDirs, "cdi-spec-dirs", strings.Join(agent.DefaultCDISpecDirs, ","), "comma-separated directories with CDI specifications, checked with --device-list-strategy=cdi")
	flag.BoolVar(&o.leases, "leases", false, "lease GPUs of the Kybernate pool to pods with the Kybernate RuntimeClass and suspend or resume them; needs --device-plugin")
	flag.StringVar(&o.runtimeClass, "runtime-class", workload.DefaultRuntimeClass, "RuntimeClass of the pods that get GPUs from the Kybernate pool")
	flag.StringVar(&o.leaseResource, "lease-resource", workload.DefaultResourceName, "extended resource that pods request pool GPUs with")
	flag.IntVar(&o.slotsPerGPU, "slots-per-gpu", 4, "scheduling slots of --lease-resource per pool GPU; more than 1 lets suspended workloads share GPUs")
	flag.StringVar(&o.nriSocket, "nri-socket", workload.DefaultNRISocket, "containerd's NRI socket")
	flag.StringVar(&o.cudaCheckpoint, "cuda-checkpoint", "/usr/local/bin/cuda-checkpoint", "path of NVIDIA's cuda-checkpoint, used when the CUDA driver API is not available")
	flag.BoolVar(&o.launchJob, "launch-job", true, "launch containers with two or more GPUs through cuda-checkpoint --launch-job, so that their tensor-parallel ranks can be checkpointed with peer-to-peer access; see the pod annotation kybernate.io/launch-job")
	flag.StringVar(&o.hostLauncher, "host-launcher", "", "path of kybernate-launch on the host; jobs start through it, so that their processes may open the job file")
	flag.StringVar(&o.hostCudaCheckpoint, "host-cuda-checkpoint", "/usr/local/bin/cuda-checkpoint", "path of cuda-checkpoint on the host, mounted into containers launched as a job")
	flag.StringVar(&o.containerdSocket, "containerd-socket", "", "containerd's socket; enables the disk tier together with --image-dir. The RuntimeClass must use Kybernate's containerd shim")
	flag.StringVar(&o.shimHandler, "shim-handler", workload.DefaultShimHandler, "containerd runtime handler of Kybernate's shim; only containers of pods with it can go to disk")
	flag.StringVar(&o.imageDir, "image-dir", "/var/lib/kybernate/images", "directory of the images on the node's disk, the same path on the host and in the agent's container")
	flag.StringVar(&o.ramBudget, "ram-budget", "", "limit for the host memory of suspended workloads, for example 200Gi or 50% of the host memory; empty means no limit")
	flag.StringVar(&o.diskBudget, "disk-budget", "", "limit for the size of all images on disk, for example 1Ti or 80% of the file system of --image-dir; empty means no limit")
	flag.DurationVar(&o.checkpointTimeout, "checkpoint-timeout", checkpoint.DefaultTimeout, "how long one checkpoint step of a process may take before it fails")
	flag.StringVar(&o.procRoot, "proc", "/proc", "proc file system of the host; the agent needs the host's PID namespace")
	flag.StringVar(&o.registry.Repository, "registry", "", "OCI repository for images of models and exported workloads, such as registry.example.com/kybernate; empty turns it off")
	flag.BoolVar(&o.registry.PlainHTTP, "registry-plain-http", false, "talk HTTP to the registry, for test registries")
	flag.StringVar(&o.registry.CredentialsFile, "registry-credentials", "", "Docker config.json with the credentials of the registry")
	flag.StringVar(&o.registry.CAFile, "registry-ca", "", "PEM file with extra CA certificates of the registry")
	showVersion := flag.Bool("version", false, "print the version and exit")
	installShim := flag.String("install-shim", "", "copy Kybernate's containerd shim and kybernate-launch from the image into this directory and exit")
	flag.Parse()

	if *installShim != "" {
		if err := copyShim(shimPath, *installShim, filepath.Base(shimPath)); err != nil {
			fmt.Fprintln(os.Stderr, "installing the shim:", err)
			os.Exit(1)
		}
		fmt.Println("installed", filepath.Join(*installShim, filepath.Base(shimPath)))
		// Containers mount kybernate-launch from the host, and images of
		// them refer to that file. Each version gets a file of its own that
		// is never replaced, so that an upgrade leaves the images intact.
		name, err := versionedName(launcherPath)
		if err == nil {
			if _, statErr := os.Stat(filepath.Join(*installShim, name)); statErr != nil {
				err = copyShim(launcherPath, *installShim, name)
			}
		}
		if err == nil {
			err = copyShim(launcherPath, *installShim, filepath.Base(launcherPath))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "installing kybernate-launch:", err)
			os.Exit(1)
		}
		fmt.Println("installed", filepath.Join(*installShim, name))
		return
	}

	if *showVersion {
		fmt.Println(version.String())
		return
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	// controller-runtime logs API warnings, for example about unknown fields.
	ctrllog.SetLogger(logr.FromSlogHandler(log.Handler()))
	if err := run(log, o); err != nil {
		log.Error("node agent stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, o options) error {
	nodeName := os.Getenv("NODE_NAME")
	if nodeName == "" {
		return errors.New("NODE_NAME is not set")
	}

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
	c, err := client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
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

	resourceNames := strings.Split(o.gpuResources, ",")
	strategy := deviceplugin.Strategy(o.deviceStrategy)
	if strategy != deviceplugin.StrategyEnvVar && strategy != deviceplugin.StrategyCDI {
		return fmt.Errorf("unknown device list strategy %q, use envvar or cdi", o.deviceStrategy)
	}
	a := &agent.Agent{
		Client: c,
		Source: inventory.NVML{},
		Allocations: allocation.PodResources{
			Socket:        o.podResourcesSocket,
			ResourceNames: resourceNames,
		},
		ResourceNames:   resourceNames,
		NodeName:        nodeName,
		Interval:        o.interval,
		PendingInterval: o.pendingInterval,
		Log:             log,
	}
	var plugin *deviceplugin.Plugin
	if o.devicePlugin {
		plugin = deviceplugin.New(log)
		plugin.Dir = o.devicePluginDir
		plugin.ResourceName = o.deviceResource
		plugin.Strategy = strategy
		plugin.CDIKind = o.cdiKind
		plugin.OnStateChange = a.Trigger
		a.Devices = plugin
		a.PluginState = plugin.State
		if strategy == deviceplugin.StrategyCDI {
			a.CDI = &agent.CDISpecs{Dirs: strings.Split(o.cdiSpecDirs, ","), Kind: o.cdiKind}
		}
	}

	var workloads *workload.Manager
	var slots *deviceplugin.Plugin
	if o.leases {
		if plugin == nil {
			return errors.New("--leases needs --device-plugin")
		}
		memInfo := filepath.Join(o.procRoot, "meminfo")
		ramBudget, err := parseBudget(o.ramBudget, func() (int64, error) {
			total, _, err := workload.HostMemory(memInfo)
			return total, err
		})
		if err != nil {
			return fmt.Errorf("--ram-budget: %w", err)
		}
		diskBudget, err := parseBudget(o.diskBudget, func() (int64, error) {
			capacity, _, err := workload.DiskSpace(o.imageDir)
			return capacity, err
		})
		if err != nil {
			return fmt.Errorf("--disk-budget: %w", err)
		}
		leases := lease.NewManager()
		leases.OnChange = a.Trigger
		workloads = &workload.Manager{
			Client:       c,
			NodeName:     nodeName,
			Pods:         podCache,
			RuntimeClass: o.runtimeClass,
			ResourceName: o.leaseResource,
			CDIKind:      o.cdiKind,
			Leases:       leases,
			Tool:         checkpointer(log, o),
			LaunchJob:    launchJobPath(o),
			Launcher:     hostLauncherPath(o.hostLauncher),
			RAMBudget:    ramBudget,
			DiskBudget:   diskBudget,
			MemInfo:      memInfo,
			Procs:        checkpoint.Procfs{Root: o.procRoot},
			Log:          log,
			OnChange:     a.Trigger,
		}
		slots = deviceplugin.New(log)
		slots.Dir = o.devicePluginDir
		slots.ResourceName = o.leaseResource
		slots.Endpoint = "kybernate-slots.sock"
		slots.Strategy = deviceplugin.StrategyNone
		slots.CountAnnotation = workload.AnnotationGPUCount
		slots.Conflicts = nil
		a.Leases = leases
		a.Workloads = workloads
		if o.containerdSocket != "" && o.imageDir != "" {
			tasks, err := containerd.Dial(o.containerdSocket, containerd.DefaultNamespace)
			if err != nil {
				return err
			}
			defer func() { _ = tasks.Close() }()
			workloads.Parker, workloads.ImageDir, workloads.ShimHandler = tasks, o.imageDir, o.shimHandler
			log.Info("disk tier enabled", "images", o.imageDir, "containerd", o.containerdSocket)
		}
		a.Profile = &profile.Reader{Proc: o.procRoot, CUDACheckpoint: o.cudaCheckpoint, Version: version.Version}
		workloads.Profile = a.CurrentProfile
		if workloads.ImageDir != "" {
			reg, err := registry.New(o.registry)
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
		a.SlotsPerGPU = o.slotsPerGPU
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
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
	server := &http.Server{Addr: o.healthAddr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}

	errs := make(chan error, 6)
	go func() { errs <- server.ListenAndServe() }()
	go func() { errs <- a.Run(ctx) }()
	if plugin != nil {
		go func() { errs <- plugin.Run(ctx) }()
	}
	if workloads != nil {
		go func() { errs <- slots.Run(ctx) }()
		go func() { errs <- workloads.RunNRI(ctx, o.nriSocket) }()
		go func() { errs <- workloads.Run(ctx) }()
		if workloads.ImageDir != "" {
			go workloads.RunImagePruner(ctx, workload.PruneInterval)
			workloads.StartTransfers()
		}
	}

	log.Info("node agent started", "version", version.Version, "commit", version.Commit, "node", nodeName,
		"interval", o.interval.String(), "podResourcesSocket", o.podResourcesSocket, "gpuResources", resourceNames,
		"devicePlugin", o.devicePlugin, "leases", o.leases)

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

// checkpointer prefers the checkpoint API of the CUDA driver and falls back
// to the cuda-checkpoint binary, which starts and initialises CUDA again for
// every step.
func checkpointer(log *slog.Logger, o options) workload.Checkpointer {
	d, err := checkpoint.LoadDriver()
	if err != nil {
		log.Warn("using cuda-checkpoint instead of the CUDA driver API", "error", err)
		return checkpoint.Tool{Path: o.cudaCheckpoint, Timeout: o.checkpointTimeout}
	}
	d.Timeout = o.checkpointTimeout
	log.Info("checkpointing through the CUDA driver API")
	return d
}

func launchJobPath(o options) string {
	if !o.launchJob {
		return ""
	}
	return o.hostCudaCheckpoint
}

// parseBudget parses a budget: a Kubernetes quantity such as 200Gi, or a
// percentage such as 50% of the total that total reports. Empty means 0.
func parseBudget(s string, total func() (int64, error)) (int64, error) {
	if s == "" {
		return 0, nil
	}
	if pct, ok := strings.CutSuffix(s, "%"); ok {
		p, err := strconv.ParseFloat(pct, 64)
		if err != nil || p <= 0 || p > 100 {
			return 0, fmt.Errorf("%q is not a percentage between 0 and 100", s)
		}
		t, err := total()
		if err != nil {
			return 0, err
		}
		return int64(float64(t) * p / 100), nil
	}
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return 0, err
	}
	return q.Value(), nil
}

// shimPath and launcherPath are where the image carries Kybernate's
// containerd shim and kybernate-launch.
const (
	shimPath     = "/usr/local/bin/containerd-shim-kybernate-v2"
	launcherPath = "/usr/local/bin/kybernate-launch"
)

// copyShim installs the shim into dir atomically: running shims keep the old
// file, new containers start the new one.
// versionedName is the file name of a binary with the start of its SHA-256.
func versionedName(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%s-%x", filepath.Base(path), h.Sum(nil)[:6]), nil
}

// hostLauncherPath is the versioned file of kybernate-launch on the host
// that matches the agent's image, or the given path if it cannot tell.
func hostLauncherPath(host string) string {
	if host == "" {
		return ""
	}
	name, err := versionedName(launcherPath)
	if err != nil {
		return host
	}
	return filepath.Join(filepath.Dir(host), name)
}

func copyShim(src, dir, name string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	tmp, err := os.CreateTemp(dir, ".containerd-shim-kybernate-v2-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, name))
}
