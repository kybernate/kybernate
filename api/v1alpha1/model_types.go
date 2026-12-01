package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ModelBuild describes how Kybernate warms an inference server up before it
// writes its image.
type ModelBuild struct {
	// InputTokens are the approximate prompt lengths of the warm-up requests.
	// +optional
	// +listType=atomic
	InputTokens []int32 `json:"inputTokens,omitempty"`
	// OutputTokens is the number of tokens generated per warm-up request.
	// +kubebuilder:default=64
	// +optional
	OutputTokens int32 `json:"outputTokens,omitempty"`
	// Requests is the number of warm-up requests per prompt length.
	// +kubebuilder:default=16
	// +optional
	Requests int32 `json:"requests,omitempty"`
	// Concurrency is the number of warm-up requests at the same time.
	// +kubebuilder:default=8
	// +optional
	Concurrency int32 `json:"concurrency,omitempty"`
	// Disabled skips the warm-up, for servers without the OpenAI chat API.
	// The image is written once the server is ready.
	// +optional
	Disabled bool `json:"disabled,omitempty"`
}

// ModelSpec is the desired state of a model.
type ModelSpec struct {
	// ServedNames are the names clients send in the field model of their
	// requests. The name of the Model is always served.
	// +optional
	// +listType=set
	ServedNames []string `json:"servedNames,omitempty"`
	// NodeName is the GPU node the model runs on. Model switching works
	// within one node; scheduling across nodes follows in a later phase.
	// +kubebuilder:validation:MinLength=1
	NodeName string `json:"nodeName"`
	// Template is the pod of the inference server. It needs the RuntimeClass
	// kybernate, requests kybernate.io/gpu and serves an OpenAI-compatible
	// API on Port. Kybernate adds its labels, annotations and the readiness
	// gate kybernate.io/gpu-ready, and pins the pod to NodeName.
	Template corev1.PodTemplateSpec `json:"template"`
	// Port is the HTTP port of the server in the pod.
	// +kubebuilder:default=8000
	// +optional
	Port int32 `json:"port,omitempty"`
	// Build tells how the server is warmed up before its image is written.
	// +optional
	Build ModelBuild `json:"build,omitempty"`
	// MaxReplicas limits the running replicas of the model.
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
	// MinStandby is the number of standbys kept in any case.
	// +optional
	MinStandby int32 `json:"minStandby,omitempty"`
	// MaxStandby limits the standbys the planner keeps.
	// +kubebuilder:default=2
	// +optional
	MaxStandby int32 `json:"maxStandby,omitempty"`
	// Priority weighs the model against others when the planner shares the
	// host memory of the node. 1 is normal, 0 keeps no standby beyond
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

// ModelPhase is the state of a model.
// +kubebuilder:validation:Enum=Pending;Building;Ready;Failed
type ModelPhase string

const (
	// ModelPending means the model has no image yet and no build runs.
	ModelPending ModelPhase = "Pending"
	// ModelBuilding means the build pod starts, warms up or is written to
	// disk.
	ModelBuilding ModelPhase = "Building"
	// ModelReady means the image exists. Replicas start from it on demand.
	ModelReady ModelPhase = "Ready"
	// ModelFailed means the build failed. The message tells why. Changing
	// the spec starts a new build.
	ModelFailed ModelPhase = "Failed"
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
	// StandbyBytes is the host memory one standby uses.
	// +optional
	StandbyBytes int64 `json:"standbyBytes,omitempty"`
	// UpdateTime is when the statistics were last written.
	// +optional
	UpdateTime *metav1.Time `json:"updateTime,omitempty"`
}

// ModelPlan is what the planner wants to keep ready for the model.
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

// ModelStatus is the observed state of a model.
type ModelStatus struct {
	// Phase of the model.
	// +optional
	Phase ModelPhase `json:"phase,omitempty"`
	// Message explains the phase.
	// +optional
	Message string `json:"message,omitempty"`
	// Image is the name of the image the replicas start from, the name of
	// its build pod.
	// +optional
	Image string `json:"image,omitempty"`
	// TemplateHash identifies the template the image was built from.
	// +optional
	TemplateHash string `json:"templateHash,omitempty"`
	// GPUCount is the number of GPUs a replica needs.
	// +optional
	GPUCount int32 `json:"gpuCount,omitempty"`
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
	// Stats are the learned demand.
	// +optional
	Stats ModelStats `json:"stats,omitempty"`
	// Plan is what the planner keeps ready.
	// +optional
	Plan ModelPlan `json:"plan,omitempty"`
	// ObservedGeneration is the generation of the spec last acted on.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// Model is an inference server that Kybernate starts on demand. The
// gateway of Kybernate serves an OpenAI-compatible API for all models. A
// request for a model without a ready replica waits while Kybernate resumes
// a standby or restores the model's image, if needed after ending idle
// replicas of other models on the same GPUs.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:shortName=mdl
// +kubebuilder:printcolumn:name="Node",type=string,JSONPath=`.spec.nodeName`
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Replicas",type=integer,JSONPath=`.status.replicas`
// +kubebuilder:printcolumn:name="Standbys",type=integer,JSONPath=`.status.standbys`
// +kubebuilder:printcolumn:name="Plan",type=integer,JSONPath=`.status.plan.standby`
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
