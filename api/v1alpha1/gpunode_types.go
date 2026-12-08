package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

// GPUNodeSpec is the desired state of the GPUs of one node.
type GPUNodeSpec struct {
	// ReservedGPUs lists the UUIDs of the GPUs that belong to the Kybernate pool.
	// GPUs that are not listed stay available to regular pods.
	// +optional
	// +listType=set
	ReservedGPUs []string `json:"reservedGPUs,omitempty"`
	// CachedImages lists images on the node's disk whose files the node
	// agent keeps in the page cache, so that restores read them from memory.
	// The gateway sets them from the plans of the models.
	// +optional
	// +listType=atomic
	CachedImages []ImageReference `json:"cachedImages,omitempty"`
	// FetchImages lists images the node agent fetches from the registry
	// into the node's disk. The gateway sets them for models whose image a
	// node with the same profile pushed, instead of building it again.
	// +optional
	// +listType=atomic
	FetchImages []ImageFetch `json:"fetchImages,omitempty"`
}

// ImageFetch asks the node agent to fetch an image of a model from the
// registry.
type ImageFetch struct {
	// Namespace and Pod name the image on the node, as if a pod of that
	// name had written it.
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Reference of the artifact in the registry.
	Reference string `json:"reference"`
	// Model and ModelUID own the image, like a built one.
	Model    string    `json:"model"`
	ModelUID types.UID `json:"modelUID"`
}

// ImageReference names an image on a node's disk by the pod it was written
// from.
type ImageReference struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
}

// GPUState describes who a GPU currently belongs to.
// +kubebuilder:validation:Enum=Free;Regular;Reserved;PendingReservation
type GPUState string

const (
	// GPUStateFree means the GPU is not reserved and not allocated to any pod.
	GPUStateFree GPUState = "Free"
	// GPUStateRegular means the kubelet has allocated the GPU to a regular pod
	// through a device plugin resource such as nvidia.com/gpu.
	GPUStateRegular GPUState = "Regular"
	// GPUStateReserved means the GPU belongs to the Kybernate pool.
	GPUStateReserved GPUState = "Reserved"
	// GPUStatePendingReservation means the GPU is reserved in the spec but is
	// still allocated to a regular pod. It joins the Kybernate pool once that
	// pod has ended and released it.
	GPUStatePendingReservation GPUState = "PendingReservation"
)

// LinkType describes how two GPUs are connected.
// +kubebuilder:validation:Enum=NVLink;PCIeSwitch;PCIeHostBridge;System
type LinkType string

const (
	// LinkTypeNVLink is a direct NVLink connection, possibly through NVSwitch.
	LinkTypeNVLink LinkType = "NVLink"
	// LinkTypePCIeSwitch is a connection through one or more PCIe switches (PIX, PXB).
	LinkTypePCIeSwitch LinkType = "PCIeSwitch"
	// LinkTypePCIeHostBridge is a connection through the CPU's PCIe host bridge (PHB, NODE).
	LinkTypePCIeHostBridge LinkType = "PCIeHostBridge"
	// LinkTypeSystem is a connection across CPU sockets (SYS).
	LinkTypeSystem LinkType = "System"
)

// GPULink is the connection from one GPU to another GPU of the same node.
type GPULink struct {
	// PeerUUID is the UUID of the other GPU.
	PeerUUID string `json:"peerUUID"`
	// Type is the kind of connection.
	Type LinkType `json:"type"`
	// NVLinks is the number of NVLink connections to the peer, if Type is NVLink.
	// +optional
	NVLinks int32 `json:"nvlinks,omitempty"`
	// P2P reports whether peer-to-peer access between both GPUs is supported.
	// +optional
	P2P bool `json:"p2p,omitempty"`
}

// PodReference names the container a GPU is allocated to.
type PodReference struct {
	// Namespace of the pod.
	Namespace string `json:"namespace"`
	// Name of the pod.
	Name string `json:"name"`
	// Container is the container inside the pod that holds the GPU.
	// +optional
	Container string `json:"container,omitempty"`
}

// GPU is the inventory record of one GPU.
type GPU struct {
	// Index is the NVML index of the GPU on its node.
	Index int32 `json:"index"`
	// UUID is the unique identifier of the GPU.
	UUID string `json:"uuid"`
	// Name is the product name, for example "NVIDIA RTX A6000".
	Name string `json:"name"`
	// PCIBusID is the PCI address of the GPU.
	// +optional
	PCIBusID string `json:"pciBusID,omitempty"`
	// PCIDeviceID identifies the GPU chip. A checkpoint can only be restored
	// onto a GPU with the same device ID.
	// +optional
	PCIDeviceID string `json:"pciDeviceID,omitempty"`
	// Architecture is the GPU generation, for example Ampere, Ada, Hopper or Blackwell.
	// +optional
	Architecture string `json:"architecture,omitempty"`
	// ComputeCapability is the CUDA compute capability, for example "8.6".
	// +optional
	ComputeCapability string `json:"computeCapability,omitempty"`
	// MemoryTotalBytes is the total VRAM.
	// +optional
	MemoryTotalBytes int64 `json:"memoryTotalBytes,omitempty"`
	// MemoryUsedBytes is the VRAM in use at the time of the last inventory.
	// +optional
	MemoryUsedBytes int64 `json:"memoryUsedBytes,omitempty"`
	// MIGEnabled reports whether the GPU is partitioned with MIG. Kybernate
	// does not manage MIG devices yet: its device plugin does not offer such a
	// GPU, and reserving it has no effect.
	// +optional
	MIGEnabled bool `json:"migEnabled,omitempty"`
	// Links describes the connections to the other GPUs of the node.
	// +optional
	// +listType=map
	// +listMapKey=peerUUID
	Links []GPULink `json:"links,omitempty"`
	// ProcessCount is the number of compute processes NVML saw on the GPU at
	// the time of the last inventory. It is informational only: whether a GPU
	// is blocked depends on AllocatedTo.
	// +optional
	ProcessCount int32 `json:"processCount,omitempty"`
	// AllocatedTo lists the containers the kubelet has allocated the GPU to
	// through a device plugin resource. A GPU with entries here is blocked by
	// regular pods, whether or not they currently run processes on it.
	// +optional
	// +listType=atomic
	AllocatedTo []PodReference `json:"allocatedTo,omitempty"`
	// State tells who the GPU currently belongs to.
	// +optional
	State GPUState `json:"state,omitempty"`
	// LeasedTo names the container of a Kybernate workload that holds the
	// GPU right now. Only GPUs of the Kybernate pool are leased.
	// +optional
	LeasedTo *PodReference `json:"leasedTo,omitempty"`
}

// GPUNodeStatus is the observed state of the GPUs of one node.
type GPUNodeStatus struct {
	// DriverVersion is the NVIDIA driver version of the node.
	// +optional
	DriverVersion string `json:"driverVersion,omitempty"`
	// CUDADriverVersion is the CUDA version supported by the driver.
	// +optional
	CUDADriverVersion string `json:"cudaDriverVersion,omitempty"`
	// GPUCount is the number of GPUs found on the node.
	// +optional
	GPUCount int32 `json:"gpuCount,omitempty"`
	// ReservedCount is the number of GPUs in the Kybernate pool.
	// +optional
	ReservedCount int32 `json:"reservedCount,omitempty"`
	// PendingCount is the number of reserved GPUs that still wait for a
	// regular pod to release them.
	// +optional
	PendingCount int32 `json:"pendingCount,omitempty"`
	// LeasedCount is the number of pool GPUs leased to Kybernate workloads.
	// +optional
	LeasedCount int32 `json:"leasedCount,omitempty"`
	// GPUs is the inventory of the node.
	// +optional
	// +listType=map
	// +listMapKey=uuid
	GPUs []GPU `json:"gpus,omitempty"`
	// LastInventoryTime is when the inventory was last refreshed.
	// +optional
	LastInventoryTime *metav1.Time `json:"lastInventoryTime,omitempty"`
	// Tiers reports how much host memory suspended workloads and how much
	// disk the images use, with the budgets of the node.
	// +optional
	Tiers *TierUsage `json:"tiers,omitempty"`
	// Images lists the images of workloads on the node's disk.
	// +optional
	// +listType=atomic
	Images []DiskImage `json:"images,omitempty"`
	// Profile describes the node as far as a checkpoint depends on it. Images
	// move through the registry only between nodes with the same profile.
	// +optional
	Profile *NodeProfile `json:"profile,omitempty"`
	// Transfers lists the recent pushes to and fetches from the registry.
	// +optional
	// +listType=atomic
	Transfers []ImageTransfer `json:"transfers,omitempty"`
	// Conditions describe the state of the node agent on this node.
	// +optional
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// TierUsage is the use of the warm tier (host memory) and the disk tier.
type TierUsage struct {
	// RAMUsedBytes is the host memory of suspended workloads.
	RAMUsedBytes int64 `json:"ramUsedBytes"`
	// RAMBudgetBytes limits RAMUsedBytes; 0 means no limit.
	// +optional
	RAMBudgetBytes int64 `json:"ramBudgetBytes,omitempty"`
	// DiskUsedBytes is the size of all images.
	DiskUsedBytes int64 `json:"diskUsedBytes"`
	// DiskBudgetBytes limits DiskUsedBytes; 0 means no limit.
	// +optional
	DiskBudgetBytes int64 `json:"diskBudgetBytes,omitempty"`
	// RAMTotalBytes is the host memory of the node.
	// +optional
	RAMTotalBytes int64 `json:"ramTotalBytes,omitempty"`
	// RAMAvailableBytes is the host memory available for new allocations,
	// MemAvailable of the kernel.
	// +optional
	RAMAvailableBytes int64 `json:"ramAvailableBytes,omitempty"`
	// DiskCapacityBytes is the size of the file system of the images.
	// +optional
	DiskCapacityBytes int64 `json:"diskCapacityBytes,omitempty"`
	// DiskAvailableBytes is the free space on that file system.
	// +optional
	DiskAvailableBytes int64 `json:"diskAvailableBytes,omitempty"`
}

// DiskImage is the image of one container on the node's disk. A pod with the
// annotation kybernate.io/restore-from naming the pod restores from it.
type DiskImage struct {
	// Namespace and Pod of the workload the image was written from.
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Container of that pod.
	Container string `json:"container"`
	// SizeBytes is the size on disk.
	SizeBytes int64 `json:"sizeBytes"`
	// GPUCount is the number of GPUs the image needs.
	GPUCount int32 `json:"gpuCount"`
	// Kept images stay after their pod is deleted.
	// +optional
	Kept bool `json:"kept,omitempty"`
	// CachedBytes is the part of the image in the page cache.
	// +optional
	CachedBytes int64 `json:"cachedBytes,omitempty"`
	// Owner is the controller of the pod the image was written from, for
	// example the Model that built it. The node agent deletes a kept image
	// once its owner no longer needs it.
	// +optional
	Owner *ImageOwner `json:"owner,omitempty"`
	// CreationTime is when the image was written.
	// +optional
	CreationTime *metav1.Time `json:"creationTime,omitempty"`
	// Registry tells where the image is in the registry: pushed after it
	// was written or fetched from there.
	// +optional
	Registry *ImageRegistry `json:"registry,omitempty"`
}

// ImageRegistry is the artifact of an image in the registry.
type ImageRegistry struct {
	// Reference of the artifact.
	Reference string `json:"reference"`
	// Digest of its manifest.
	// +optional
	Digest string `json:"digest,omitempty"`
	// Fetched tells that the node fetched the image rather than wrote it.
	// +optional
	Fetched bool `json:"fetched,omitempty"`
}

// NodeProfile is what a checkpoint written on a node depends on. A checkpoint
// restores only on a node with the same GPU chip, CPU, kernel, driver and
// tools, and with the same masks containerd puts on a container's /sys.
type NodeProfile struct {
	// Hash identifies the profile; equal hashes mean equal profiles.
	Hash string `json:"hash"`
	// Complete is false when a value could not be read. A node with an
	// incomplete profile shares no images.
	Complete bool `json:"complete"`
	// Missing lists the values that could not be read.
	// +optional
	// +listType=atomic
	Missing []string `json:"missing,omitempty"`
	// Kernel release.
	// +optional
	Kernel string `json:"kernel,omitempty"`
	// Driver is the version of the NVIDIA driver.
	// +optional
	Driver string `json:"driver,omitempty"`
	// GPUChips are the PCI device IDs of the GPUs, sorted and unique.
	// +optional
	// +listType=atomic
	GPUChips []string `json:"gpuChips,omitempty"`
	// CPU is the vendor and model of the CPUs.
	// +optional
	CPU string `json:"cpu,omitempty"`
	// CPUFlags is a hash of the CPU flags.
	// +optional
	CPUFlags string `json:"cpuFlags,omitempty"`
	// CPUs is the number of logical CPUs.
	// +optional
	CPUs int32 `json:"cpus,omitempty"`
	// ThermalThrottleCPUs is the number of CPUs with thermal_throttle in
	// sysfs; containerd masks it for each of them.
	// +optional
	ThermalThrottleCPUs int32 `json:"thermalThrottleCPUs"`
	// Powercap tells whether the node has /sys/devices/virtual/powercap.
	// +optional
	Powercap bool `json:"powercap"`
	// CRIU, Runc and CUDACheckpoint are hashes of the binaries on the host.
	// +optional
	CRIU string `json:"criu,omitempty"`
	// +optional
	Runc string `json:"runc,omitempty"`
	// +optional
	CUDACheckpoint string `json:"cudaCheckpoint,omitempty"`
	// ImageFormat is the version of the format Kybernate writes images in.
	// It changes only when images of older versions can no longer be
	// restored, not with every release of Kybernate.
	// +optional
	ImageFormat int32 `json:"imageFormat,omitempty"`
}

// TransferDirection tells whether an image went to or came from the registry.
// +kubebuilder:validation:Enum=Push;Fetch
type TransferDirection string

const (
	// TransferPush is an upload to the registry.
	TransferPush TransferDirection = "Push"
	// TransferFetch is a download from the registry.
	TransferFetch TransferDirection = "Fetch"
)

// TransferPhase is the state of a transfer.
// +kubebuilder:validation:Enum=Running;Succeeded;Failed
type TransferPhase string

const (
	TransferRunning   TransferPhase = "Running"
	TransferSucceeded TransferPhase = "Succeeded"
	TransferFailed    TransferPhase = "Failed"
)

// ImageTransfer is a push or a fetch of an image.
type ImageTransfer struct {
	Direction TransferDirection `json:"direction"`
	// Namespace and Pod name the image on the node.
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	// Reference in the registry.
	Reference string        `json:"reference"`
	Phase     TransferPhase `json:"phase"`
	// Message explains a failure.
	// +optional
	Message string `json:"message,omitempty"`
	// Bytes transferred; files already in the registry are not counted.
	// +optional
	Bytes int64 `json:"bytes,omitempty"`
	// Seconds the transfer took.
	// +optional
	Seconds string `json:"seconds,omitempty"`
	// Time the transfer started.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// ImageOwner names the controller of the pod an image was written from.
type ImageOwner struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
}

// GPUNode describes the GPUs of one Kubernetes node and which of them belong
// to Kybernate. Its name is the name of the node.
//
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=gpun
// +kubebuilder:printcolumn:name="GPUs",type=integer,JSONPath=`.status.gpuCount`
// +kubebuilder:printcolumn:name="Reserved",type=integer,JSONPath=`.status.reservedCount`
// +kubebuilder:printcolumn:name="Pending",type=integer,JSONPath=`.status.pendingCount`
// +kubebuilder:printcolumn:name="Leased",type=integer,JSONPath=`.status.leasedCount`
// +kubebuilder:printcolumn:name="Driver",type=string,JSONPath=`.status.driverVersion`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type GPUNode struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GPUNodeSpec   `json:"spec,omitempty"`
	Status GPUNodeStatus `json:"status,omitempty"`
}

// GPUNodeList is a list of GPUNodes.
//
// +kubebuilder:object:root=true
type GPUNodeList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GPUNode `json:"items"`
}
