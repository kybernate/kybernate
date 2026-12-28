package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelBuild describes how Kybernate warms an inference server up before it
// writes its image.
type ModelBuild struct {
	// InputTokens are the approximate prompt lengths of the warm-up requests.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:Minimum=1
	// +kubebuilder:validation:items:Maximum=1048576
	// +optional
	// +listType=atomic
	InputTokens []int32 `json:"inputTokens,omitempty"`
	// OutputTokens is the number of tokens generated per warm-up request.
	// +kubebuilder:default=64
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1048576
	// +optional
	OutputTokens int32 `json:"outputTokens,omitempty"`
	// Requests is the number of warm-up requests per prompt length.
	// +kubebuilder:default=16
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=10000
	// +optional
	Requests int32 `json:"requests,omitempty"`
	// Concurrency is the number of warm-up requests at the same time.
	// +kubebuilder:default=8
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1024
	// +optional
	Concurrency int32 `json:"concurrency,omitempty"`
	// Disabled skips the warm-up, for servers without the OpenAI chat API.
	// The image is written once the server is ready.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// ImagePolicy tells on which nodes a model's image is built.
// +kubebuilder:validation:Enum=OnDemand;Everywhere
type ImagePolicy string

const (
	// ImagesOnDemand builds the image on the first node, and on further
	// nodes when a replica is needed and no node with an image has room.
	ImagesOnDemand ImagePolicy = "OnDemand"
	// ImagesEverywhere builds the image on every node of the placement.
	ImagesEverywhere ImagePolicy = "Everywhere"
)

// ModelPlacement chooses the nodes a model may run on.
type ModelPlacement struct {
	// NodeNames lists the nodes the model may run on.
	// +optional
	// +listType=set
	NodeNames []string `json:"nodeNames,omitempty"`
	// NodeSelector selects the nodes by their labels.
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`
	// MaxReplicasPerNode limits the replicas on one node; 0 means no limit.
	// +optional
	MaxReplicasPerNode int32 `json:"maxReplicasPerNode,omitempty"`
	// Images tells on which nodes the image is built. Every node builds its
	// own image: an image fits only the node it was written on.
	// +kubebuilder:default=OnDemand
	// +optional
	Images ImagePolicy `json:"images,omitempty"`
}

// ModelAccess controls who may use a model through the gateway.
type ModelAccess struct {
	// APIKeys are the keys clients send as "Authorization: Bearer <key>".
	// Only the SHA-256 hash of each key is stored. Without keys the model
	// takes requests without a key, unless the gateway requires keys.
	// +optional
	// +listType=map
	// +listMapKey=name
	APIKeys []APIKey `json:"apiKeys,omitempty"`
}

// APIKey is one API key of a model.
type APIKey struct {
	// Name tells the keys apart, for example by the client that uses it.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// SHA256 is the SHA-256 hash of the key, hex encoded in lower case,
	// for example from: printf %s "$KEY" | sha256sum
	// +kubebuilder:validation:Pattern=`^[0-9a-f]{64}$`
	SHA256 string `json:"sha256"`
}

// ModelSpec is the desired state of a model.
type ModelSpec struct {
	// ServedNames are the names clients send in the field model of their
	// requests. The name of the Model is always served. Clients reach every
	// name as <namespace>/<name>, and as the name alone if the gateway
	// allows short names for the namespace. The gateway hands the server
	// the name without the namespace.
	// +optional
	// +listType=set
	ServedNames []string `json:"servedNames,omitempty"`
	// Access controls who may use the model through the gateway.
	// +optional
	Access ModelAccess `json:"access,omitempty"`
	// NodeName runs the model on this one node. It is short for
	// placement.nodeNames with one entry.
	// +optional
	NodeName string `json:"nodeName,omitempty"`
	// Placement chooses the nodes the model may run on. Without it and
	// without NodeName, the model may run on every node whose Kybernate pool
	// has enough GPUs.
	// +kubebuilder:default={}
	// +optional
	Placement ModelPlacement `json:"placement,omitempty"`
	// Template is the pod of the inference server. It needs the RuntimeClass
	// kybernate, requests kybernate.io/gpu and serves an OpenAI-compatible
	// API on Port. Kybernate adds its labels, annotations and the readiness
	// gate kybernate.io/gpu-ready, and pins each pod to the node it chose.
	// The tolerations of the template are matched against the taints of the
	// nodes.
	Template corev1.PodTemplateSpec `json:"template"`
	// Port is the HTTP port of the server in the pod.
	// +kubebuilder:default=8000
	// +optional
	Port int32 `json:"port,omitempty"`
	// Build tells how the server is warmed up before its image is written.
	// +optional
	Build ModelBuild `json:"build,omitempty"`
	// MinReplicas is the number of replicas that run in any case, also
	// without requests. Idle replicas end only down to it.
	// +kubebuilder:validation:Minimum=0
	// +optional
	MinReplicas int32 `json:"minReplicas,omitempty"`
	// MaxReplicas limits the running replicas of the model on all nodes.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=1
	// +optional
	MaxReplicas int32 `json:"maxReplicas,omitempty"`
	// RequestsPerReplica is the number of concurrent requests one replica
	// serves well. More requests start another replica, up to MaxReplicas.
	// +kubebuilder:default=8
	// +kubebuilder:validation:Minimum=1
	// +optional
	RequestsPerReplica int32 `json:"requestsPerReplica,omitempty"`
	// MinStandby is the number of standbys kept in any case, on all nodes
	// together.
	// +optional
	MinStandby int32 `json:"minStandby,omitempty"`
	// MaxStandby limits the standbys the planner keeps on all nodes
	// together.
	// +kubebuilder:default=2
	// +optional
	MaxStandby int32 `json:"maxStandby,omitempty"`
	// Priority weighs the model against others when the planner shares the
	// host memory of a node. 1 is normal, 0 keeps no standby beyond
	// MinStandby.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +optional
	Priority int32 `json:"priority,omitempty"`
	// IdleAfter is how long a replica without requests keeps running
	// before it ends. Its GPUs are given to other models earlier when they
	// need them.
	// +kubebuilder:default="5m"
	// +optional
	IdleAfter metav1.Duration `json:"idleAfter,omitempty"`
	// MaxQueue is the number of requests that wait for a replica. More are
	// rejected with 429 Too Many Requests.
	// +kubebuilder:default=100
	// +optional
	MaxQueue int32 `json:"maxQueue,omitempty"`
	// QueueTimeout is how long a request waits for a replica before it is
	// rejected with 503 Service Unavailable.
	// +kubebuilder:default="10m"
	// +optional
	QueueTimeout metav1.Duration `json:"queueTimeout,omitempty"`
}

// ModelPhase is the state of a model, or of its image on one node.
// +kubebuilder:validation:Enum=Pending;Building;Ready;Failed;Unavailable
type ModelPhase string

const (
	// ModelPending means there is no image yet and no build runs.
	ModelPending ModelPhase = "Pending"
	// ModelBuilding means the build pod starts, warms up or is written to
	// disk.
	ModelBuilding ModelPhase = "Building"
	// ModelReady means the image exists. Replicas start from it on demand.
	// A model is Ready when one of its nodes is.
	ModelReady ModelPhase = "Ready"
	// ModelFailed means the build failed. The message tells why. Changing
	// the spec starts a new build.
	ModelFailed ModelPhase = "Failed"
	// ModelUnavailable means a node of the placement takes no new pods now,
	// for example because it is cordoned, not ready, or its pool has too few
	// GPUs. The message tells why.
	ModelUnavailable ModelPhase = "Unavailable"
)

// ReplicaRole is what a pod of a model is for.
// +kubebuilder:validation:Enum=Build;Standby;Replica
type ReplicaRole string

const (
	// RoleBuild is the pod whose image the replicas start from.
	RoleBuild ReplicaRole = "Build"
	// RoleStandby is a pod restored from the image and kept suspended in
	// host memory, without GPUs.
	RoleStandby ReplicaRole = "Standby"
	// RoleReplica is a pod that serves requests, or is about to.
	RoleReplica ReplicaRole = "Replica"
)

// ModelPod is a pod of a model.
type ModelPod struct {
	// Name of the pod.
	Name string `json:"name"`
	// Node the pod runs on.
	// +optional
	Node string `json:"node,omitempty"`
	// Role of the pod.
	Role ReplicaRole `json:"role"`
	// Phase is the phase of the pod's GPUWorkload.
	// +optional
	Phase WorkloadPhase `json:"phase,omitempty"`
	// Ready reports whether the pod serves requests.
	// +optional
	Ready bool `json:"ready,omitempty"`
	// Draining reports that the gateway sends the pod no new requests and
	// ends it once its requests are done.
	// +optional
	Draining bool `json:"draining,omitempty"`
	// GPUs are the GPUs the pod holds.
	// +optional
	// +listType=atomic
	GPUs []string `json:"gpus,omitempty"`
}

// ActivationSource tells where a replica came from.
// +kubebuilder:validation:Enum=Standby;Image;Running
type ActivationSource string

const (
	// SourceStandby is a standby resumed onto GPUs.
	SourceStandby ActivationSource = "Standby"
	// SourceImage is a pod restored from the image on disk or in the page
	// cache.
	SourceImage ActivationSource = "Image"
	// SourceRunning means a replica was already running.
	SourceRunning ActivationSource = "Running"
)

// ModelActivation is the last start of a replica on demand.
type ModelActivation struct {
	// Time the request arrived that started the replica.
	Time metav1.Time `json:"time"`
	// Node the replica started on.
	// +optional
	Node string `json:"node,omitempty"`
	// Source of the replica.
	Source ActivationSource `json:"source"`
	// Seconds from the arrival of the request until the replica was ready.
	Seconds string `json:"seconds"`
	// Evicted lists the replicas of other models that ended to free GPUs.
	// +optional
	// +listType=atomic
	Evicted []string `json:"evicted,omitempty"`
}

// ModelStats are what the gateway learned about the demand for a model. The
// planner decides the standbys from them. Rates are decimal strings.
type ModelStats struct {
	// RequestRate is the mean number of requests per second, with a
	// half-life of five minutes.
	// +optional
	RequestRate string `json:"requestRate,omitempty"`
	// RequestRateLong is the same with a half-life of six hours.
	// +optional
	RequestRateLong string `json:"requestRateLong,omitempty"`
	// DemandRate is the mean number of demand events per hour, with a
	// half-life of one hour. A demand event is the need for another replica:
	// the first one when none runs, or one more when the running ones are
	// busy.
	// +optional
	DemandRate string `json:"demandRate,omitempty"`
	// WeeklyDemand holds demand events per hour for the 168 hours of a week,
	// starting Monday 00:00 UTC, as a decaying mean over past weeks, in
	// thousandths.
	// +optional
	// +listType=atomic
	WeeklyDemand []int32 `json:"weeklyDemand,omitempty"`
	// RampUp counts activations by the number of replicas needed within the
	// first minute: index 0 counts activations that needed one replica,
	// index 1 two, and so on.
	// +optional
	// +listType=atomic
	RampUp []int32 `json:"rampUp,omitempty"`
	// RampRequests is the mean number of requests in the first minute after
	// an activation.
	// +optional
	RampRequests string `json:"rampRequests,omitempty"`
	// StandbySeconds, ImageSeconds and CachedImageSeconds are the mean times
	// to a ready replica from a standby, from the image on disk and from the
	// image in the page cache.
	// +optional
	StandbySeconds string `json:"standbySeconds,omitempty"`
	// +optional
	ImageSeconds string `json:"imageSeconds,omitempty"`
	// +optional
	CachedImageSeconds string `json:"cachedImageSeconds,omitempty"`
	// BuildSeconds is the mean time of a build, from its pod to the written
	// image. The scheduler weighs a build on a further node with it.
	// +optional
	BuildSeconds string `json:"buildSeconds,omitempty"`
	// FetchSeconds is the mean time to fetch the image from the registry.
	// +optional
	FetchSeconds string `json:"fetchSeconds,omitempty"`
	// Nodes are the start times per node, for at most 16 nodes. The times
	// above are the means over all nodes; the scheduler uses a node's own
	// times where it has them.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []ModelNodeStats `json:"nodes,omitempty"`
	// StandbyBytes is the host memory one standby uses.
	// +optional
	StandbyBytes int64 `json:"standbyBytes,omitempty"`
	// UpdateTime is when the statistics were last written.
	// +optional
	UpdateTime *metav1.Time `json:"updateTime,omitempty"`
}

// ModelPlan is what the planner wants to keep ready for the model on a node.
type ModelPlan struct {
	// Standby is the number of standbys.
	// +optional
	Standby int32 `json:"standby"`
	// CacheImage keeps the image files in the page cache of the node.
	// +optional
	CacheImage bool `json:"cacheImage,omitempty"`
	// Reason explains the plan.
	// +optional
	Reason string `json:"reason,omitempty"`
	// Time the plan last changed.
	// +optional
	Time *metav1.Time `json:"time,omitempty"`
}

// ModelNode is the state of a model on one node of its placement.
type ModelNode struct {
	// Name of the node.
	Name string `json:"name"`
	// Phase of the model's image on the node.
	Phase ModelPhase `json:"phase"`
	// Message explains the phase.
	// +optional
	Message string `json:"message,omitempty"`
	// Image is the name of the image on the node, the name of its build pod.
	// +optional
	Image string `json:"image,omitempty"`
	// TemplateHash identifies the template the image was built from.
	// +optional
	TemplateHash string `json:"templateHash,omitempty"`
	// Replicas is the number of ready replicas on the node.
	// +optional
	Replicas int32 `json:"replicas"`
	// Standbys is the number of standbys on the node ready to resume.
	// +optional
	Standbys int32 `json:"standbys"`
	// Plan is what the planner keeps ready on the node.
	// +optional
	Plan ModelPlan `json:"plan,omitempty"`
	// Readiness tells how the next replica would start on the node now.
	// +optional
	Readiness *NodeReadiness `json:"readiness,omitempty"`
	// ImageSource tells how the node got its image: Build or Registry.
	// +optional
	ImageSource ImageSource `json:"imageSource,omitempty"`
}

// ImageSource tells how a node got the image of a model.
// +kubebuilder:validation:Enum=Build;Registry
type ImageSource string

const (
	// ImageFromBuild means the node built the image itself.
	ImageFromBuild ImageSource = "Build"
	// ImageFromRegistry means the node fetched the image of a node with the
	// same profile from the registry.
	ImageFromRegistry ImageSource = "Registry"
)

// ReadinessSource is how a replica would start on a node.
// +kubebuilder:validation:Enum=Standby;Cache;Disk;Fetch;Build;Building;NoRoom;Limit;Unavailable
type ReadinessSource string

const (
	// ReadyFromStandby resumes a standby on the node.
	ReadyFromStandby ReadinessSource = "Standby"
	// ReadyFromCache restores the node's image from the page cache.
	ReadyFromCache ReadinessSource = "Cache"
	// ReadyFromDisk restores the node's image from disk.
	ReadyFromDisk ReadinessSource = "Disk"
	// ReadyAfterFetch fetches the image of a node with the same profile from
	// the registry first.
	ReadyAfterFetch ReadinessSource = "Fetch"
	// ReadyAfterBuild builds the image on the node first.
	ReadyAfterBuild ReadinessSource = "Build"
	// ReadyBuilding means the node's image is being built.
	ReadyBuilding ReadinessSource = "Building"
	// ReadyNoRoom means the node's GPUs are taken and no replica can end.
	ReadyNoRoom ReadinessSource = "NoRoom"
	// ReadyLimit means the node runs maxReplicasPerNode replicas.
	ReadyLimit ReadinessSource = "Limit"
	// ReadyUnavailable means the node takes no new pods of the model.
	ReadyUnavailable ReadinessSource = "Unavailable"
)

// NodeReadiness is how the next replica of a model would start on a node.
type NodeReadiness struct {
	// Source of the start.
	Source ReadinessSource `json:"source"`
	// Seconds is the expected time to a ready replica, for the sources that
	// can start one.
	// +optional
	Seconds string `json:"seconds,omitempty"`
	// FreeGPUs is the number of pool GPUs of the node nobody holds.
	// +optional
	FreeGPUs int32 `json:"freeGPUs"`
	// Evict lists the replicas of other models that would end for the start.
	// +optional
	// +listType=atomic
	Evict []string `json:"evict,omitempty"`
	// Reason explains the sources that cannot start a replica now.
	// +optional
	Reason string `json:"reason,omitempty"`
}

// ModelNodeStats are the measured start times of a model on one node.
type ModelNodeStats struct {
	// Name of the node.
	Name string `json:"name"`
	// +optional
	StandbySeconds string `json:"standbySeconds,omitempty"`
	// +optional
	CachedImageSeconds string `json:"cachedImageSeconds,omitempty"`
	// +optional
	ImageSeconds string `json:"imageSeconds,omitempty"`
	// +optional
	BuildSeconds string `json:"buildSeconds,omitempty"`
	// +optional
	FetchSeconds string `json:"fetchSeconds,omitempty"`
}

// ActionKind is an action asked for through an annotation of the Model.
// +kubebuilder:validation:Enum=Wake;EndReplica;EndIdle;Build
type ActionKind string

const (
	// ActionWake starts a replica if none runs: kybernate.io/wake.
	ActionWake ActionKind = "Wake"
	// ActionEndReplica drains and ends one replica: kybernate.io/end-replica.
	ActionEndReplica ActionKind = "EndReplica"
	// ActionEndIdle ends the idle replicas down to minReplicas:
	// kybernate.io/end-idle.
	ActionEndIdle ActionKind = "EndIdle"
	// ActionBuild builds the image on a node: kybernate.io/build-on.
	ActionBuild ActionKind = "Build"
)

// ModelAction is an action the gateway carried out or refused.
type ModelAction struct {
	// Kind of the action.
	Kind ActionKind `json:"kind"`
	// Value of the annotation.
	// +optional
	Value string `json:"value,omitempty"`
	// Time the gateway handled it.
	Time metav1.Time `json:"time"`
	// Succeeded reports whether the gateway carried the action out.
	Succeeded bool `json:"succeeded"`
	// Message tells what happened.
	// +optional
	Message string `json:"message,omitempty"`
}

// ModelStatus is the observed state of a model.
type ModelStatus struct {
	// Phase of the model: Ready when one node has an image.
	// +optional
	Phase ModelPhase `json:"phase,omitempty"`
	// Message explains the phase.
	// +optional
	Message string `json:"message,omitempty"`
	// TemplateHash identifies the current template.
	// +optional
	TemplateHash string `json:"templateHash,omitempty"`
	// GPUCount is the number of GPUs a replica needs.
	// +optional
	GPUCount int32 `json:"gpuCount,omitempty"`
	// Nodes is the state of the model on every node of its placement and on
	// nodes where it still has pods.
	// +optional
	// +listType=map
	// +listMapKey=name
	Nodes []ModelNode `json:"nodes,omitempty"`
	// Replicas is the number of ready replicas.
	// +optional
	Replicas int32 `json:"replicas"`
	// Standbys is the number of standbys ready to resume.
	// +optional
	Standbys int32 `json:"standbys"`
	// Queued is the number of requests waiting for a replica.
	// +optional
	Queued int32 `json:"queued"`
	// Pods lists the pods of the model.
	// +optional
	// +listType=map
	// +listMapKey=name
	Pods []ModelPod `json:"pods,omitempty"`
	// LastActivation is the last start of a replica on demand.
	// +optional
	LastActivation *ModelActivation `json:"lastActivation,omitempty"`
	// LastAction is the last action asked for through an annotation.
	// +optional
	LastAction *ModelAction `json:"lastAction,omitempty"`
	// Stats are the learned demand.
	// +optional
	Stats ModelStats `json:"stats,omitempty"`
	// ObservedGeneration is the generation of the spec last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// Model is an inference server that Kybernate starts on demand. The
// gateway of Kybernate serves an OpenAI-compatible API for all models. Every
// node of the model's placement builds its own image. A request for a model
// without a ready replica waits while Kybernate picks a node and resumes a
// standby there or restores the image, if needed after ending idle replicas
// of other models on the same GPUs.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mdl
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Nodes",type=string,JSONPath=`.status.nodes[*].name`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.replicas`
// +kubebuilder:printcolumn:name="Standbys",type=integer,JSONPath=`.status.standbys`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type Model struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   ModelSpec   `json:"spec"`
	Status ModelStatus `json:"status,omitempty"`
}

// ModelList is a list of models.
// +kubebuilder:object:root=true
type ModelList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []Model `json:"items"`
}
