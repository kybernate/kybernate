// Package nodeagent runs the node agent: the GPU inventory, the device
// plugin, GPU leases, the warm and the disk tier and the registry of one node.
package nodeagent

import (
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"github.com/kybernate/kybernate/internal/agent"
	"github.com/kybernate/kybernate/internal/allocation"
	"github.com/kybernate/kybernate/internal/checkpoint"
	"github.com/kybernate/kybernate/internal/deviceplugin"
	"github.com/kybernate/kybernate/internal/registry"
	"github.com/kybernate/kybernate/internal/workload"
)

// Config holds the settings of the node agent. RegisterFlags binds them to
// command-line flags.
type Config struct {
	// NodeName is the node the agent runs on, from the environment
	// variable NODE_NAME.
	NodeName            string
	HealthAddr          string
	Interval            time.Duration
	PendingInterval     time.Duration
	PodResourcesSocket  string
	GPUResources        string
	DevicePlugin        bool
	DevicePluginDir     string
	DeviceResource      string
	DeviceStrategy      string
	CDIKind             string
	CDISpecDirs         string
	Leases              bool
	RuntimeClass        string
	LeaseResource       string
	SlotsPerGPU         int
	NRISocket           string
	CUDACheckpoint      string
	HostCUDACheckpoint  string
	HostLauncher        string
	LaunchJob           bool
	ContainerdSocket    string
	ShimHandler         string
	ImageDir            string
	RAMBudget           string
	DiskBudget          string
	NamespaceDiskBudget string
	CheckpointTimeout   time.Duration
	ProcRoot            string
	Registry            registry.Config
}

// RegisterFlags binds the settings to flags of fs, with their defaults.
func (c *Config) RegisterFlags(fs *flag.FlagSet) {
	fs.StringVar(&c.HealthAddr, "health-addr", ":8081", "address of the health endpoints /healthz and /readyz")
	fs.DurationVar(&c.Interval, "interval", time.Minute, "how often the GPU inventory is refreshed")
	fs.DurationVar(&c.PendingInterval, "pending-interval", agent.DefaultPendingInterval, "how often the inventory is refreshed while a reserved GPU waits for its release")
	fs.StringVar(&c.PodResourcesSocket, "pod-resources-socket", allocation.DefaultSocket, "path of the kubelet's PodResources socket")
	fs.StringVar(&c.GPUResources, "gpu-resources", strings.Join(allocation.DefaultResourceNames, ","), "comma-separated device plugin resources that allocate GPUs")
	fs.BoolVar(&c.DevicePlugin, "device-plugin", false, "offer the GPUs to the kubelet as a device plugin and keep reserved GPUs away from regular pods; replaces the NVIDIA device plugin")
	fs.StringVar(&c.DevicePluginDir, "device-plugin-dir", deviceplugin.DefaultDir, "the kubelet's device plugin directory")
	fs.StringVar(&c.DeviceResource, "device-plugin-resource", deviceplugin.DefaultResourceName, "resource name the device plugin offers the GPUs as")
	fs.StringVar(&c.DeviceStrategy, "device-list-strategy", string(deviceplugin.StrategyEnvVar), "how GPUs are handed to containers: envvar (NVIDIA_VISIBLE_DEVICES, needs the NVIDIA runtime) or cdi")
	fs.StringVar(&c.CDIKind, "cdi-kind", deviceplugin.DefaultCDIKind, "CDI device kind of the GPUs, used with --device-list-strategy=cdi")
	fs.StringVar(&c.CDISpecDirs, "cdi-spec-dirs", strings.Join(agent.DefaultCDISpecDirs, ","), "comma-separated directories with CDI specifications, checked with --device-list-strategy=cdi")
	fs.BoolVar(&c.Leases, "leases", false, "lease GPUs of the Kybernate pool to pods with the Kybernate RuntimeClass and suspend or resume them; needs --device-plugin")
	fs.StringVar(&c.RuntimeClass, "runtime-class", workload.DefaultRuntimeClass, "RuntimeClass of the pods that get GPUs from the Kybernate pool")
	fs.StringVar(&c.LeaseResource, "lease-resource", workload.DefaultResourceName, "extended resource that pods request pool GPUs with")
	fs.IntVar(&c.SlotsPerGPU, "slots-per-gpu", 4, "scheduling slots of --lease-resource per pool GPU; more than 1 lets suspended workloads share GPUs")
	fs.StringVar(&c.NRISocket, "nri-socket", workload.DefaultNRISocket, "containerd's NRI socket")
	fs.StringVar(&c.CUDACheckpoint, "cuda-checkpoint", "/usr/local/bin/cuda-checkpoint", "path of NVIDIA's cuda-checkpoint, used when the CUDA driver API is not available")
	fs.BoolVar(&c.LaunchJob, "launch-job", true, "launch containers with two or more GPUs through cuda-checkpoint --launch-job, so that their tensor-parallel ranks can be checkpointed with peer-to-peer access; see the pod annotation kybernate.io/launch-job")
	fs.StringVar(&c.HostLauncher, "host-launcher", "", "path of kybernate-launch on the host; jobs start through it, so that their processes may open the job file")
	fs.StringVar(&c.HostCUDACheckpoint, "host-cuda-checkpoint", "/usr/local/bin/cuda-checkpoint", "path of cuda-checkpoint on the host, mounted into containers launched as a job")
	fs.StringVar(&c.ContainerdSocket, "containerd-socket", "", "containerd's socket; enables the disk tier together with --image-dir. The RuntimeClass must use Kybernate's containerd shim")
	fs.StringVar(&c.ShimHandler, "shim-handler", workload.DefaultShimHandler, "containerd runtime handler of Kybernate's shim; only containers of pods with it can go to disk")
	fs.StringVar(&c.ImageDir, "image-dir", "/var/lib/kybernate/images", "directory of the images on the node's disk, the same path on the host and in the agent's container")
	fs.StringVar(&c.RAMBudget, "ram-budget", "", "limit for the host memory of suspended workloads, for example 200Gi or 50% of the host memory; empty means no limit")
	fs.StringVar(&c.NamespaceDiskBudget, "disk-budget-per-namespace", "", "limit for the size of the images of each namespace on disk, in the form of --disk-budget; empty means no limit")
	fs.StringVar(&c.DiskBudget, "disk-budget", "", "limit for the size of all images on disk, for example 1Ti or 80% of the file system of --image-dir; empty means no limit")
	fs.DurationVar(&c.CheckpointTimeout, "checkpoint-timeout", checkpoint.DefaultTimeout, "how long one checkpoint step of a process may take before it fails")
	fs.StringVar(&c.ProcRoot, "proc", "/proc", "proc file system of the host; the agent needs the host's PID namespace")
	fs.StringVar(&c.Registry.Repository, "registry", "", "OCI repository for images of models and exported workloads, such as registry.example.com/kybernate; empty turns it off")
	fs.BoolVar(&c.Registry.PlainHTTP, "registry-plain-http", false, "talk HTTP to the registry, for test registries")
	fs.StringVar(&c.Registry.CredentialsFile, "registry-credentials", "", "Docker config.json with the credentials of the registry")
	fs.StringVar(&c.Registry.CAFile, "registry-ca", "", "PEM file with extra CA certificates of the registry")
	fs.StringVar(&c.Registry.SigningKeyFile, "registry-signing-key", "", "file with the cluster's key for image signatures; pushed images are signed and only images with a valid signature are fetched")
}

// Validate checks settings that depend on each other.
func (c *Config) Validate() error {
	if c.NodeName == "" {
		return errors.New("NODE_NAME is not set")
	}
	if s := deviceplugin.Strategy(c.DeviceStrategy); s != deviceplugin.StrategyEnvVar && s != deviceplugin.StrategyCDI {
		return fmt.Errorf("unknown device list strategy %q, use envvar or cdi", c.DeviceStrategy)
	}
	if c.Leases && !c.DevicePlugin {
		return errors.New("--leases needs --device-plugin")
	}
	return nil
}
