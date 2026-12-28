// Package agent keeps the GPUNode resource of the local node up to date.
package agent

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/allocation"
	"github.com/kybernate/kybernate/internal/deviceplugin"
	"github.com/kybernate/kybernate/internal/inventory"
	"github.com/kybernate/kybernate/internal/lease"
	"github.com/kybernate/kybernate/internal/profile"
)

// DefaultPendingInterval is how often the agent checks for released GPUs
// while a reservation waits for a regular pod to end.
const DefaultPendingInterval = 5 * time.Second

// watchRetryDelay is the pause before a failed watch is started again.
const watchRetryDelay = 5 * time.Second

// RegistryReporter moves images through the registry. The workload manager
// implements it.
type RegistryReporter interface {
	SetFetchImages([]v1alpha1.ImageFetch)
	Transfers() []v1alpha1.ImageTransfer
}

// profileRefresh is how often the profile of the node is read again.
const profileRefresh = 10 * time.Minute

// LeaseHolders reports, per leased GPU, the container holding it.
// InventorySink receives details of the inventory. The workload manager
// implements it.
type InventorySink interface {
	SetPeerToPeer(map[string][]string)
	SetGPUMemory(map[string]int64)
}

// TierReporter reports the warm and the disk tier. The workload manager
// implements it.
type TierReporter interface {
	Tiers() (v1alpha1.TierUsage, []v1alpha1.DiskImage)
}

// ImageCacher keeps the images named in the GPUNode's spec in the page
// cache. The workload manager implements it.
type ImageCacher interface {
	SetCachedImages([]v1alpha1.ImageReference)
}

type LeaseHolders interface {
	LeaseHolders() map[string]v1alpha1.PodReference
	Kick()
}

// DeviceSink receives the GPUs of the node and their reservations after every
// successful refresh. The device plugin implements it.
type DeviceSink interface {
	Update(devices []deviceplugin.Device)
}

// Agent publishes the GPU inventory of one node as a GPUNode resource.
type Agent struct {
	Client client.WithWatch
	// Source reads the GPUs of the node.
	Source inventory.Source
	// Allocations reads which containers the kubelet has allocated GPUs to.
	Allocations allocation.Source
	// ResourceNames are the device plugin resources that allocate GPUs. Pods
	// requesting one of them on this node trigger a refresh when they change.
	ResourceNames []string
	NodeName      string
	// Interval is the regular refresh interval.
	Interval time.Duration
	// PendingInterval is the refresh interval while a reservation waits for
	// its GPU to be released and after a failed refresh. It defaults to
	// DefaultPendingInterval.
	PendingInterval time.Duration
	Log             *slog.Logger
	// Devices, if set, receives the GPUs and reservations, for example the
	// device plugin that enforces the reservations.
	Devices DeviceSink
	// PluginState, if set, reports the state of the device plugin as the
	// condition DevicePluginReady.
	PluginState func() deviceplugin.State
	// CDI, if set, checks that the CDI specifications describe every GPU and
	// reports the result as the condition CDIReady.
	CDI *CDISpecs
	// Runtime, if set, lists what containerd lacks for the leases and the
	// disk tier; the agent reports it as the condition RuntimeReady.
	Runtime func(ctx context.Context) []string
	// Leases, if set, receives the Kybernate pool after every refresh: the
	// reserved GPUs that no regular pod holds.
	Leases *lease.Manager
	// Workloads reports which container holds which leased GPU.
	Workloads LeaseHolders
	// Inventory, if set, learns after every inventory which GPUs have
	// peer-to-peer access to each other and how much memory they use.
	Inventory InventorySink
	// Tiers, if set, reports the use of host memory and disk by suspended
	// and parked workloads.
	Tiers TierReporter
	// Slots, if set, receives one scheduling slot of kybernate.io/gpu per
	// pool GPU and SlotsPerGPU.
	Slots       DeviceSink
	SlotsPerGPU int
	// Profile, if set, reads the profile of the node for the status.
	Profile *profile.Reader
	// Now returns the current time. It defaults to time.Now.
	Now func() time.Time

	profileMu   sync.Mutex
	profile     *v1alpha1.NodeProfile
	profileAt   time.Time
	ready       atomic.Bool
	pending     atomic.Bool
	lastUnknown string
	lastMIG     string
	triggerOnce sync.Once
	triggers    chan struct{}
}

func (a *Agent) triggerChan() chan struct{} {
	a.triggerOnce.Do(func() { a.triggers = make(chan struct{}, 1) })
	return a.triggers
}

// Trigger asks for a refresh as soon as possible, for example after the
// state of the device plugin has changed.
func (a *Agent) Trigger() {
	select {
	case a.triggerChan() <- struct{}{}:
	default:
	}
}

// Ready reports whether the inventory has been published at least once.
func (a *Agent) Ready() bool { return a.ready.Load() }

// Run publishes the inventory immediately and then whenever the spec of the
// GPUNode changes, a GPU pod on the node changes, or the interval elapses.
// While a reservation waits for its GPU, the shorter PendingInterval applies.
func (a *Agent) Run(ctx context.Context) error {
	triggers := a.triggerChan()
	trigger := a.Trigger

	go a.watchLoop(ctx, "GPUNode", func(ctx context.Context) (watch.Interface, error) {
		return a.Client.Watch(ctx, &v1alpha1.GPUNodeList{}, client.MatchingFields{"metadata.name": a.NodeName})
	}, SpecChanged(), trigger)
	go a.watchLoop(ctx, "pods", func(ctx context.Context) (watch.Interface, error) {
		return a.Client.Watch(ctx, &corev1.PodList{}, client.MatchingFields{"spec.nodeName": a.NodeName})
	}, GPUPodChanged(a.ResourceNames), trigger)

	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		case <-triggers:
		}
		next := a.nextInterval()
		if err := a.Sync(ctx); err != nil {
			a.Log.Error("publishing the GPU inventory failed, retrying soon", "error", err)
			next = a.shortInterval()
		}
		timer.Reset(next)
	}
}

// Sync collects the inventory and the allocations once and writes them to the
// GPUNode status.
//
// A GPU must never belong to a regular pod and to the Kybernate pool at once.
// So the order matters: first a GPU that is no longer reserved leaves the
// pool, then the device plugin learns the reservations and refuses the
// reserved GPUs, then the kubelet tells which GPUs it had given away before,
// and only then may a GPU join the pool.
func (a *Agent) Sync(ctx context.Context) error {
	inv, collectErr := a.Source.Collect()

	gpuNode, err := a.ensureGPUNode(ctx)
	if err != nil {
		return err
	}
	reserved := slices.Clone(gpuNode.Spec.ReservedGPUs)
	if collectErr == nil {
		a.withdraw(inv, gpuNode)
	}

	var allocs Allocations
	var allocErr error
	if collectErr == nil {
		var list []allocation.Allocation
		if list, allocErr = a.Allocations.List(ctx); allocErr == nil {
			var unknown []string
			allocs, unknown = MapAllocations(list, inv.GPUs)
			a.reportUnknown(unknown)
		}
	}

	var cdiMissing []string
	var cdiErr error
	if a.CDI != nil && collectErr == nil {
		cdiMissing, cdiErr = a.CDI.Missing(inv.GPUs)
	}

	var runtimeProblems []string
	if a.Runtime != nil {
		runtimeProblems = a.Runtime(ctx)
	}

	var previous v1alpha1.GPUNodeStatus
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := a.Client.Get(ctx, types.NamespacedName{Name: a.NodeName}, gpuNode); err != nil {
			return err
		}
		previous = *gpuNode.Status.DeepCopy()
		switch {
		case collectErr != nil:
			gpuNode.Status = FailedStatus(gpuNode.Status, ReasonCollectFailed, collectErr)
		case allocErr != nil:
			gpuNode.Status = FailedStatus(gpuNode.Status, ReasonAllocationsFailed, allocErr)
		default:
			gpuNode.Status = BuildStatus(inv, allocs, gpuNode.Spec, gpuNode.Status, metav1.NewTime(a.now()))
		}
		a.setConditions(&gpuNode.Status, collectErr == nil, cdiMissing, cdiErr)
		a.setRuntimeCondition(&gpuNode.Status, runtimeProblems)
		a.setLeases(&gpuNode.Status)
		if a.Tiers != nil {
			if c, ok := a.Tiers.(ImageCacher); ok {
				c.SetCachedImages(gpuNode.Spec.CachedImages)
			}
			usage, images := a.Tiers.Tiers()
			gpuNode.Status.Tiers, gpuNode.Status.Images = &usage, images
			if r, ok := a.Tiers.(RegistryReporter); ok {
				r.SetFetchImages(gpuNode.Spec.FetchImages)
				gpuNode.Status.Transfers = r.Transfers()
			}
		}
		if collectErr == nil {
			gpuNode.Status.Profile = a.readProfile(gpuNode.Status)
		}
		return a.Client.Status().Update(ctx, gpuNode)
	})
	if err != nil {
		return fmt.Errorf("updating the status of GPUNode %s: %w", a.NodeName, err)
	}
	if collectErr != nil {
		return fmt.Errorf("collecting the GPU inventory: %w", collectErr)
	}
	if allocErr != nil {
		return fmt.Errorf("reading the GPU allocations: %w", allocErr)
	}

	if a.Inventory != nil {
		a.Inventory.SetPeerToPeer(PeerToPeer(inv))
		a.Inventory.SetGPUMemory(GPUMemory(inv))
	}
	settling := false
	if a.Leases != nil {
		pool := LeasePool(inv, gpuNode.Status)
		var recent map[string]bool
		if r, ok := a.Devices.(AllocationWatcher); ok {
			recent = r.AllocatedWithin(allocationSettle)
		}
		pool = slices.DeleteFunc(pool, func(g lease.GPU) bool {
			// The kubelet lists an allocation only some time after the device
			// plugin granted it, and a reservation newer than the start of
			// this round was unknown to the plugin until then.
			wait := recent[g.UUID] || !slices.Contains(reserved, g.UUID)
			settling = settling || wait
			return wait
		})
		a.Leases.SetPool(pool)
		if a.Slots != nil {
			a.Slots.Update(Slots(len(pool), a.SlotsPerGPU))
		}
		if a.Workloads != nil {
			a.Workloads.Kick()
		}
	}
	a.reportReservedMIG(ReservedMIGGPUs(inv, gpuNode.Spec))
	a.pending.Store(settling || HasPending(gpuNode.Status))
	a.logTransitions(previous, gpuNode.Status)
	if !a.ready.Swap(true) {
		a.Log.Info("GPU inventory published", "gpus", len(inv.GPUs), "driver", inv.DriverVersion)
	}
	return nil
}

// AllocationWatcher tells which GPUs were allocated to regular pods within
// the given time. The device plugin implements it.
type AllocationWatcher interface {
	AllocatedWithin(d time.Duration) map[string]bool
}

// allocationSettle is how long the kubelet may take to list an allocation.
const allocationSettle = 10 * time.Second

// withdraw takes GPUs that are no longer reserved out of the pool and tells
// the device plugin the reservations. Leases that remain on such a GPU keep
// it away from regular pods.
func (a *Agent) withdraw(inv inventory.Node, gpuNode *v1alpha1.GPUNode) {
	if a.Leases != nil {
		a.Leases.SetPool(slices.DeleteFunc(a.Leases.Pool(), func(g lease.GPU) bool {
			return !slices.Contains(gpuNode.Spec.ReservedGPUs, g.UUID)
		}))
	}
	if a.Devices == nil {
		return
	}
	leased := map[string]bool{}
	if a.Leases != nil {
		for g := range a.Leases.Leases() {
			leased[g] = true
		}
	}
	if r, ok := a.Workloads.(interface{ Recovered() bool }); ok && !r.Recovered() {
		// Right after the start the leases are not known yet; the last status
		// names the GPUs in use.
		for _, g := range gpuNode.Status.GPUs {
			if g.LeasedTo != nil {
				leased[g.UUID] = true
			}
		}
	}
	a.Devices.Update(PluginDevices(inv, gpuNode.Spec, leased))
}

// setLeases shows in the status which container holds which pool GPU.
func (a *Agent) setLeases(status *v1alpha1.GPUNodeStatus) {
	status.LeasedCount = 0
	var holders map[string]v1alpha1.PodReference
	if a.Workloads != nil {
		holders = a.Workloads.LeaseHolders()
	}
	for i := range status.GPUs {
		g := &status.GPUs[i]
		g.LeasedTo = nil
		if h, ok := holders[g.UUID]; ok {
			g.LeasedTo = &h
			status.LeasedCount++
		}
	}
}

// setRuntimeCondition adds RuntimeReady, if the agent checks it.
func (a *Agent) setRuntimeCondition(status *v1alpha1.GPUNodeStatus, problems []string) {
	if a.Runtime == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionRuntimeReady)
		return
	}
	cond := metav1.Condition{Type: ConditionRuntimeReady, Status: metav1.ConditionTrue, Reason: ReasonRuntimeComplete,
		Message: "containerd is set up for Kybernate."}
	if len(problems) > 0 {
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, ReasonRuntimeIncomplete, strings.Join(problems, "; ")
	}
	meta.SetStatusCondition(&status.Conditions, cond)
}

// setConditions adds DevicePluginReady and CDIReady, if the agent checks them.
func (a *Agent) setConditions(status *v1alpha1.GPUNodeStatus, collected bool, cdiMissing []string, cdiErr error) {
	if a.PluginState == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionDevicePluginReady)
	} else {
		st := a.PluginState()
		cond := metav1.Condition{Type: ConditionDevicePluginReady, Status: metav1.ConditionFalse, Reason: st.Reason, Message: st.Message}
		if st.Registered {
			cond.Status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&status.Conditions, cond)
	}
	if a.CDI == nil {
		meta.RemoveStatusCondition(&status.Conditions, ConditionCDIReady)
		return
	}
	if !collected {
		return
	}
	cond := metav1.Condition{Type: ConditionCDIReady, Status: metav1.ConditionTrue, Reason: ReasonCDIComplete,
		Message: "The CDI specification describes every GPU."}
	switch {
	case cdiErr != nil:
		cond.Status, cond.Reason, cond.Message = metav1.ConditionFalse, ReasonCDIUnreadable, cdiErr.Error()
	case len(cdiMissing) > 0:
		cond.Status, cond.Reason = metav1.ConditionFalse, ReasonCDIIncomplete
		cond.Message = fmt.Sprintf("The CDI specification lacks GPU(s) %s. Check nvidia-ctk cdi list and the systemd unit nvidia-cdi-refresh.", strings.Join(cdiMissing, ", "))
	}
	meta.SetStatusCondition(&status.Conditions, cond)
}

// SpecChanged returns a filter for GPUNode watch events that passes when the
// spec changed, detected through metadata.generation. Status updates written
// by the agent itself do not change the generation and are ignored.
func SpecChanged() func(watch.Event) bool {
	var lastGeneration int64
	return func(ev watch.Event) bool {
		gpuNode, ok := ev.Object.(*v1alpha1.GPUNode)
		if !ok {
			return false
		}
		if ev.Type == watch.Deleted {
			lastGeneration = 0
			return true
		}
		changed := gpuNode.Generation != lastGeneration
		lastGeneration = gpuNode.Generation
		return changed
	}
}

// GPUPodChanged returns a filter for pod watch events that passes for pods
// requesting one of the given GPU resources.
func GPUPodChanged(resourceNames []string) func(watch.Event) bool {
	return func(ev watch.Event) bool {
		pod, ok := ev.Object.(*corev1.Pod)
		return ok && requestsGPU(pod, resourceNames)
	}
}

func requestsGPU(pod *corev1.Pod, resourceNames []string) bool {
	containers := slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers)
	for _, c := range containers {
		for _, name := range resourceNames {
			if _, ok := c.Resources.Limits[corev1.ResourceName(name)]; ok {
				return true
			}
			if _, ok := c.Resources.Requests[corev1.ResourceName(name)]; ok {
				return true
			}
		}
	}
	return false
}

// watchLoop keeps a watch running until the context ends and calls trigger
// for every relevant event. A watch that fails or ends is started again.
func (a *Agent) watchLoop(ctx context.Context, what string, start func(context.Context) (watch.Interface, error), relevant func(watch.Event) bool, trigger func()) {
	for ctx.Err() == nil {
		w, err := start(ctx)
		if err != nil {
			a.Log.Warn("watch failed, retrying", "resource", what, "error", err)
			sleep(ctx, watchRetryDelay)
			continue
		}
		a.consume(w, relevant, trigger)
		w.Stop()
		sleep(ctx, time.Second)
	}
}

func (a *Agent) consume(w watch.Interface, relevant func(watch.Event) bool, trigger func()) {
	for ev := range w.ResultChan() {
		if ev.Type == watch.Error {
			return
		}
		if relevant(ev) {
			trigger()
		}
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (a *Agent) nextInterval() time.Duration {
	if a.pending.Load() {
		return a.shortInterval()
	}
	return a.Interval
}

// shortInterval applies while a reservation waits and after a failed refresh,
// for example while the kubelet restarts.
func (a *Agent) shortInterval() time.Duration {
	if a.PendingInterval > 0 {
		return a.PendingInterval
	}
	return DefaultPendingInterval
}

// reportUnknown logs device IDs that match no GPU, once per distinct set.
func (a *Agent) reportUnknown(unknown []string) {
	key := strings.Join(unknown, ",")
	if key == a.lastUnknown {
		return
	}
	a.lastUnknown = key
	if len(unknown) > 0 {
		a.Log.Warn("the kubelet reports GPU devices that match no GPU of the node", "deviceIDs", unknown)
	}
}

// reportReservedMIG logs reserved GPUs with MIG enabled, once per distinct set.
func (a *Agent) reportReservedMIG(uuids []string) {
	key := strings.Join(uuids, ",")
	if key == a.lastMIG {
		return
	}
	a.lastMIG = key
	if len(uuids) > 0 {
		a.Log.Warn("reserved GPUs have MIG enabled; Kybernate does not support MIG yet and cannot use them", "uuids", uuids)
	}
}

func (a *Agent) logTransitions(previous, current v1alpha1.GPUNodeStatus) {
	before := make(map[string]v1alpha1.GPUState, len(previous.GPUs))
	for _, gpu := range previous.GPUs {
		before[gpu.UUID] = gpu.State
	}
	for _, gpu := range current.GPUs {
		if from, ok := before[gpu.UUID]; ok && from != gpu.State {
			a.Log.Info("GPU state changed", "uuid", gpu.UUID, "index", gpu.Index, "from", from, "to", gpu.State)
		}
	}
}

// ensureGPUNode returns the GPUNode of the local node and creates it if it
// does not exist yet. The Node owns it, so it is deleted together with the Node.
func (a *Agent) ensureGPUNode(ctx context.Context) (*v1alpha1.GPUNode, error) {
	gpuNode := &v1alpha1.GPUNode{}
	err := a.Client.Get(ctx, types.NamespacedName{Name: a.NodeName}, gpuNode)
	if err == nil {
		return gpuNode, nil
	}
	if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("reading GPUNode %s: %w", a.NodeName, err)
	}

	node := &corev1.Node{}
	if err := a.Client.Get(ctx, types.NamespacedName{Name: a.NodeName}, node); err != nil {
		return nil, fmt.Errorf("reading Node %s: %w", a.NodeName, err)
	}
	gpuNode = &v1alpha1.GPUNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: a.NodeName,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "v1",
				Kind:       "Node",
				Name:       node.Name,
				UID:        node.UID,
			}},
		},
	}
	if err := a.Client.Create(ctx, gpuNode); err != nil && !apierrors.IsAlreadyExists(err) {
		return nil, fmt.Errorf("creating GPUNode %s: %w", a.NodeName, err)
	}
	a.Log.Info("GPUNode created", "name", a.NodeName)
	return gpuNode, nil
}

func (a *Agent) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

// PeerToPeer lists for every GPU the GPUs whose memory it can access directly.
func PeerToPeer(inv inventory.Node) map[string][]string {
	peers := map[string][]string{}
	for _, g := range inv.GPUs {
		for _, l := range g.Links {
			if l.P2P {
				peers[g.UUID] = append(peers[g.UUID], l.PeerUUID)
			}
		}
	}
	return peers
}

// GPUMemory lists the used memory of every GPU, by UUID.
func GPUMemory(inv inventory.Node) map[string]int64 {
	used := map[string]int64{}
	for _, g := range inv.GPUs {
		used[g.UUID] = int64(g.MemoryUsedBytes)
	}
	return used
}

// readProfile returns the profile of the node, read again every
// profileRefresh and when the driver or the GPUs change.
func (a *Agent) readProfile(status v1alpha1.GPUNodeStatus) *v1alpha1.NodeProfile {
	if a.Profile == nil {
		return nil
	}
	var chips []string
	for _, g := range status.GPUs {
		if g.PCIDeviceID != "" && !slices.Contains(chips, g.PCIDeviceID) {
			chips = append(chips, g.PCIDeviceID)
		}
	}
	slices.Sort(chips)
	a.profileMu.Lock()
	defer a.profileMu.Unlock()
	p := a.profile
	stale := p == nil || a.now().Sub(a.profileAt) > profileRefresh || p.Driver != status.DriverVersion || !slices.Equal(chips, p.GPUChips)
	if stale {
		fresh := a.Profile.Read(status.DriverVersion, chips)
		if p == nil || fresh.Hash != p.Hash {
			a.Log.Info("node profile", "hash", fresh.Hash, "complete", fresh.Complete, "missing", fresh.Missing)
		}
		a.profile, a.profileAt = &fresh, a.now()
	}
	return a.profile.DeepCopy()
}

// CurrentProfile returns the last profile read, or nil.
func (a *Agent) CurrentProfile() *v1alpha1.NodeProfile {
	a.profileMu.Lock()
	defer a.profileMu.Unlock()
	return a.profile.DeepCopy()
}
