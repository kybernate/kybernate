package workload

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/containerd/nri/pkg/api"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// The disk tier. A suspended workload, whose GPU state is in host memory, is
// written with CRIU into an image on the node's disk by Kybernate's containerd
// shim. Its processes end, the pod keeps running for Kubernetes. Reading the
// image back gives a suspended workload again, which resumes as usual.
//
// An image can also start new pods: a pod with the annotation
// kybernate.io/restore-from names the pod whose image it restores. Such a pod
// leases no GPU until it resumes and may resume on any free GPU set of the
// pool, so one image can feed several replicas.

const (
	// AnnotationRestoreFrom on a pod names a pod of the same namespace whose
	// image on this node the new pod restores instead of starting fresh.
	// On a container, set by the node agent, it is the image directory for
	// the shim.
	AnnotationRestoreFrom = "kybernate.io/restore-from"
	// AnnotationStandby on a pod restored from an image keeps it suspended
	// after the restore: a standby that holds no GPU and resumes in seconds.
	AnnotationStandby = "kybernate.io/standby"
	// AnnotationKeepImage on a pod keeps its image on disk after the pod is
	// deleted, so that later pods can restore from it.
	AnnotationKeepImage = "kybernate.io/keep-image"
	// AnnotationDeviceGPUs on a container lists the GPUs whose devices it
	// has, when they differ from the GPUs its processes see.
	AnnotationDeviceGPUs = "kybernate.io/device-gpus"

	// imageMetaFile is written by the node agent next to the shim's files.
	imageMetaFile = "kybernate-workload.json"
)

// Parker moves containers to disk and back. containerd.Tasks implements it.
type Parker interface {
	Park(ctx context.Context, containerID, dir string) error
	Restore(ctx context.Context, containerID string) error
}

// imageMeta describes an image for the node agent.
type imageMeta struct {
	Namespace string `json:"namespace"`
	// NamespaceUID tells the namespace apart from a later one of this name.
	NamespaceUID types.UID `json:"namespaceUID,omitempty"`
	Pod          string    `json:"pod"`
	PodUID       types.UID `json:"podUID"`
	Container    string    `json:"container"`
	GPUCount     int       `json:"gpuCount"`
	// Visible are the GPUs the processes see, Physical the GPUs their state
	// was on, in the same order.
	Visible  []string  `json:"visible"`
	Physical []string  `json:"physical"`
	Keep     bool      `json:"keep,omitempty"`
	Created  time.Time `json:"created"`
	// LaunchJob reports that the container was launched through
	// cuda-checkpoint, which a restored container must mount as well.
	LaunchJob bool `json:"launchJob,omitempty"`
	// Owner is the controller of the pod, see pruneImages.
	Owner *metav1.OwnerReference `json:"owner,omitempty"`
	// TemplateHash is the template of the model a build pod ran.
	TemplateHash string `json:"templateHash,omitempty"`
	// Registry tells where the image is in the registry.
	Registry *imageRegistry `json:"registry,omitempty"`
	// For and ForUID name the pod that continues an exported workload
	// fetched from the registry; the image goes with that pod.
	For    string    `json:"for,omitempty"`
	ForUID types.UID `json:"forUID,omitempty"`
	// Profile is the hash of the profile of the node the image was written
	// on, see staleImage.
	Profile string `json:"profile,omitempty"`
}

var namePattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`)

// imageDir is where the image of a container of a pod lives.
func (m *Manager) imageDir(namespace, pod, container string) string {
	return filepath.Join(m.ImageDir, namespace, pod, container)
}

func readImageMeta(dir string) (*imageMeta, error) {
	b, err := os.ReadFile(filepath.Join(dir, imageMetaFile))
	if err != nil {
		return nil, err
	}
	var meta imageMeta
	if err := json.Unmarshal(b, &meta); err != nil {
		return nil, fmt.Errorf("reading %s: %w", filepath.Join(dir, imageMetaFile), err)
	}
	return &meta, nil
}

func writeImageMeta(dir string, meta *imageMeta) error {
	b, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, imageMetaFile), b, 0o600)
}

// namespaceUID returns the UID of a namespace, or "" if it does not exist.
func (m *Manager) namespaceUID(ctx context.Context, name string) (types.UID, error) {
	ns := &corev1.Namespace{}
	if err := m.Client.Get(ctx, types.NamespacedName{Name: name}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading the namespace %s: %w", name, err)
	}
	return ns.UID, nil
}

func removeImage(dir string) error {
	var errs error
	for _, d := range []string{dir, dir + ".work", dir + ".restore"} {
		errs = errors.Join(errs, os.RemoveAll(d))
	}
	return errs
}

// DefaultShimHandler is the runtime handler of Kybernate's containerd shim.
const DefaultShimHandler = "kybernate"

func (m *Manager) shimHandler() string {
	if m.ShimHandler != "" {
		return m.ShimHandler
	}
	return DefaultShimHandler
}

// errNoShim explains why a container cannot go to disk.
func (m *Manager) errNoShim(c *container) error {
	return fmt.Errorf("container %s does not run with Kybernate's containerd shim (runtime handler %s), so it cannot be written to disk; "+
		"recreate the pod once the RuntimeClass uses that handler", c.Name, m.shimHandler())
}

// diskReady reports why the disk tier is not available, or "".
func (m *Manager) diskReady() string {
	if m.Parker == nil || m.ImageDir == "" {
		return "the disk tier is not enabled on this node; it needs Kybernate's containerd shim, see the installation guide"
	}
	return ""
}

// park writes a suspended workload to disk.
func (m *Manager) park(ctx context.Context, key podKey, cs []*container, w *v1alpha1.GPUWorkload) {
	if why := m.diskReady(); why != "" {
		m.setPhase(key, v1alpha1.PhaseSuspended, why)
		return
	}
	pod, err := m.getPod(ctx, key.Namespace, key.Name, key.UID)
	if err != nil {
		m.setPhase(key, v1alpha1.PhaseSuspended, "writing to disk failed: "+err.Error())
		return
	}
	for _, c := range cs {
		if !c.Shim {
			m.setPhase(key, v1alpha1.PhaseSuspended, m.errNoShim(c).Error())
			return
		}
	}
	if err := m.checkDiskBudget(key.Namespace, cs); err != nil {
		m.setPhase(key, v1alpha1.PhaseSuspended, err.Error())
		m.Log.Warn("not writing a workload to disk", "pod", key.Namespace+"/"+key.Name, "error", err)
		return
	}
	if pod.Annotations[AnnotationKeepImage] == "true" || w.Spec.State == v1alpha1.WorkloadExported {
		if open := m.externalConnections(ctx, cs); len(open) > 0 {
			msg := fmt.Sprintf("not written to disk: connections from outside the pod are open (%s), and an image with them cannot continue in another pod; "+
				"close them, for example keep health checks from waiting for the GPU, and try again", strings.Join(open, ", "))
			m.setPhase(key, v1alpha1.PhaseSuspended, msg)
			m.Log.Warn("not writing a workload to disk", "pod", key.Namespace+"/"+key.Name, "connections", open)
			return
		}
	}
	nsUID, err := m.namespaceUID(ctx, key.Namespace)
	if err != nil {
		m.setPhase(key, v1alpha1.PhaseSuspended, "writing to disk failed: "+err.Error())
		return
	}
	start := m.now()
	m.setPhase(key, v1alpha1.PhaseParking, "")
	_ = m.writeStatus(ctx, key, cs)

	var parked []*container
	for _, c := range cs {
		dir := m.imageDir(key.Namespace, key.Name, c.Name)
		if old, err := readImageMeta(dir); err == nil && old.PodUID != c.Pod.UID && old.Keep {
			m.failPark(ctx, key, cs, parked, fmt.Errorf("the image %s of an earlier pod of the same name is kept; delete it first", dir))
			return
		}
		if err := removeImage(dir); err != nil {
			m.failPark(ctx, key, cs, parked, err)
			return
		}
		profile, _ := m.profileHash()
		m.mu.Lock()
		meta := &imageMeta{
			Namespace: key.Namespace, NamespaceUID: nsUID, Pod: key.Name, PodUID: c.Pod.UID, Container: c.Name, GPUCount: c.Count,
			Visible: slices.Clone(c.Visible), Physical: slices.Clone(c.Physical),
			Keep: pod.Annotations[AnnotationKeepImage] == "true", Created: m.now().UTC(), LaunchJob: c.Job,
			TemplateHash: pod.Labels[LabelTemplateHash], Profile: profile,
		}
		if owner := metav1.GetControllerOf(pod); owner != nil {
			meta.Owner = &metav1.OwnerReference{APIVersion: owner.APIVersion, Kind: owner.Kind, Name: owner.Name, UID: owner.UID}
		}
		m.mu.Unlock()
		if err := m.Parker.Park(ctx, c.ID, dir); err != nil {
			pids, perr := m.Procs.ContainerPIDs(c.ID)
			if perr == nil && len(pids) == 0 {
				// The call failed, but the processes are gone: the shim may
				// have written them, or still be at it.
				m.mu.Lock()
				m.returning[key] = m.now()
				m.mu.Unlock()
				m.setPhase(key, v1alpha1.PhaseParking, "writing to disk failed: "+err.Error())
				m.Log.Warn("writing a workload to disk failed, getting it back", "pod", key.String(), "error", err)
				return
			}
			if rerr := removeImage(dir); rerr != nil {
				m.Log.Warn("deleting a partial image failed", "dir", dir, "error", rerr)
			}
			m.failPark(ctx, key, cs, parked, err)
			return
		}
		if err := writeImageMeta(dir, meta); err != nil {
			// Nobody would find an image without it after a restart.
			m.failPark(ctx, key, cs, append(parked, c), fmt.Errorf("writing the image description: %w", err))
			return
		}
		parked = append(parked, c)
	}
	d := m.now().Sub(start)
	m.setPhase(key, v1alpha1.PhaseDisk, "")
	m.setImage(key, key.Name)
	m.setDuration(key, "park", d)
	m.Log.Info("workload written to disk", "pod", key.Namespace+"/"+key.Name, "seconds", seconds(d))
	m.changed()
}

// failPark reports a failed park. Containers already on disk come back, so
// the workload is suspended again as a whole.
func (m *Manager) failPark(ctx context.Context, key podKey, cs, parked []*container, err error) {
	for _, c := range parked {
		if rerr := m.Parker.Restore(ctx, c.ID); rerr != nil {
			m.setPhase(key, v1alpha1.PhaseFailed, fmt.Sprintf("writing to disk failed: %v; reading %s back failed: %v; delete the pod", err, c.Name, rerr))
			m.Log.Error("a workload is partly on disk", "pod", key.Namespace+"/"+key.Name, "error", err, "restore", rerr)
			return
		}
	}
	m.setPhase(key, v1alpha1.PhaseSuspended, "writing to disk failed: "+err.Error())
	m.Log.Warn("writing a workload to disk failed, it stays suspended", "pod", key.Namespace+"/"+key.Name, "error", err)
	_ = m.writeStatus(ctx, key, cs)
}

// unpark reads a workload back from disk. It is suspended afterwards.
func (m *Manager) unpark(ctx context.Context, key podKey, cs []*container, w *v1alpha1.GPUWorkload) bool {
	if why := m.diskReady(); why != "" {
		m.setPhase(key, v1alpha1.PhaseDisk, why)
		return false
	}
	start := m.now()
	m.setPhase(key, v1alpha1.PhaseRestoring, "")
	_ = m.writeStatus(ctx, key, cs)
	for _, c := range cs {
		if err := m.Parker.Restore(ctx, c.ID); err != nil {
			m.setPhase(key, v1alpha1.PhaseFailed, "reading back from disk failed: "+err.Error()+"; delete the pod")
			m.Log.Error("reading a workload back from disk failed", "pod", key.Namespace+"/"+key.Name, "error", err)
			return false
		}
	}
	d := m.now().Sub(start)
	m.setPhase(key, v1alpha1.PhaseSuspended, "")
	m.setDuration(key, "restore", d)
	m.Log.Info("workload read back from disk", "pod", key.Namespace+"/"+key.Name, "seconds", seconds(d))
	return true
}

// restoreFrom prepares a new container that restores the image named by its
// pod. It leases no GPU: the container gets the devices of every pool GPU
// of the image's chip and resumes onto free ones later. It returns false if
// the pod does not restore from an image.
func (m *Manager) restoreFrom(ctx context.Context, pod *corev1.Pod, c *container, adj *api.ContainerAdjustment) (bool, error) {
	name := pod.Annotations[AnnotationRestoreFrom]
	if name == "" {
		return false, nil
	}
	return true, m.restoreImage(ctx, pod, c, adj, name)
}

// restoreImage prepares a new container that restores the image name of
// its namespace on this node.
func (m *Manager) restoreImage(ctx context.Context, pod *corev1.Pod, c *container, adj *api.ContainerAdjustment, name string) error {
	if why := m.diskReady(); why != "" {
		return errors.New(why)
	}
	if !c.Shim {
		return m.errNoShim(c)
	}
	if !namePattern.MatchString(name) {
		return fmt.Errorf("invalid image name %q in the annotation %s", name, AnnotationRestoreFrom)
	}
	dir := m.imageDir(pod.Namespace, name, c.Name)
	meta, err := readImageMeta(dir)
	if err != nil {
		return fmt.Errorf("no image of pod %s/%s for container %s on node %s: %w", pod.Namespace, name, c.Name, m.NodeName, err)
	}
	if why := m.staleImage(meta); why != "" {
		return fmt.Errorf("the image %s cannot be restored on node %s: %s", dir, m.NodeName, why)
	}
	if meta.NamespaceUID != "" {
		nctx, cancel := context.WithTimeout(ctx, leaseCall)
		uid, err := m.namespaceUID(nctx, pod.Namespace)
		cancel()
		if err != nil {
			return fmt.Errorf("checking the namespace of the image %s: %w", dir, err)
		}
		if uid != meta.NamespaceUID {
			return fmt.Errorf("the image %s belongs to an earlier namespace of the name %s", dir, pod.Namespace)
		}
	}
	if meta.GPUCount != c.Count {
		return fmt.Errorf("the image %s holds %d GPUs, the container requests %d", dir, meta.GPUCount, c.Count)
	}
	if len(meta.Physical) == 0 || len(meta.Visible) != len(meta.Physical) || len(meta.Physical) < meta.GPUCount {
		return fmt.Errorf("the image %s does not describe its GPUs", dir)
	}
	chips := map[string]string{}
	for _, g := range m.Leases.Pool() {
		chips[g.UUID] = g.Chip
	}
	chip := chips[meta.Physical[0]]
	var devices []string
	for _, g := range m.Leases.Pool() {
		if chip == "" || g.Chip == chip {
			devices = append(devices, g.UUID)
		}
	}
	if len(devices) < c.Count {
		return fmt.Errorf("the pool of node %s has %d GPUs for an image that needs %d", m.NodeName, len(devices), c.Count)
	}
	c.Visible, c.Physical, c.Devices = meta.Visible, meta.Physical, devices
	c.Isolation = v1alpha1.IsolationMigratable
	if meta.LaunchJob {
		// CRIU restores the mounts of the original container.
		if m.LaunchJob == "" {
			return fmt.Errorf("the image %s was launched through cuda-checkpoint, which the node agent does not mount (--launch-job)", dir)
		}
		m.mountLaunchJob(adj)
		adj.AddAnnotation(AnnotationLaunchedAsJob, "true")
		c.Job = true
	}
	for _, g := range devices {
		adj.AddCDIDevice(&api.CDIDevice{Name: m.cdiKind() + "=" + g})
	}
	adj.AddEnv("NVIDIA_VISIBLE_DEVICES", "void")
	adj.AddAnnotation(AnnotationRestoreFrom, dir)
	adj.AddAnnotation(AnnotationVisibleGPUs, strings.Join(c.Visible, ","))
	adj.AddAnnotation(AnnotationDeviceGPUs, strings.Join(devices, ","))
	adj.AddAnnotation(AnnotationGPUCount, fmt.Sprint(c.Count))
	return nil
}

// deleteImage removes the image of a container that ended, unless its pod
// asked to keep it.
func (m *Manager) deleteImage(c *container) {
	if m.ImageDir == "" {
		return
	}
	dir := m.imageDir(c.Pod.Namespace, c.Pod.Name, c.Name)
	meta, err := readImageMeta(dir)
	if err != nil || meta.PodUID != c.Pod.UID || meta.Keep {
		return
	}
	if err := removeImage(dir); err != nil {
		m.Log.Warn("deleting an image failed", "dir", dir, "error", err)
		return
	}
	// The directories of the pod and the namespace go when they are empty.
	_ = os.Remove(filepath.Dir(dir))
	_ = os.Remove(filepath.Dir(filepath.Dir(dir)))
	m.Log.Info("image deleted", "pod", c.Pod.Namespace+"/"+c.Pod.Name, "container", c.Name)
	m.changed()
}

// staleImage tells why an image cannot be restored on this node, or returns
// "" if it can, or if that cannot be told. An image holds the state of the
// processes as the driver, the kernel and the tools of its node left it, so
// it is restored only on a node with the same profile, as in the registry:
// after an update of the driver, the kernel, CRIU, runc, cuda-checkpoint or
// Kybernate, the node builds or writes its images anew. Images written while
// the profile was incomplete record none and are stale once it is complete.
func (m *Manager) staleImage(im *imageMeta) string {
	hash, err := m.profileHash()
	if err != nil {
		return ""
	}
	switch im.Profile {
	case hash:
		return ""
	case "":
		return "it records no node profile, so it was written by an older node agent or while the profile was incomplete"
	}
	return fmt.Sprintf("it was written on the node profile %s, the node now has the profile %s", im.Profile, hash)
}

// Images lists the images on the node's disk with their size. Stale images
// are left out: they cannot be restored and go at the next prune.
func (m *Manager) Images() []v1alpha1.DiskImage {
	if m.ImageDir == "" {
		return nil
	}
	var out []v1alpha1.DiskImage
	metas, _ := filepath.Glob(filepath.Join(m.ImageDir, "*", "*", "*", imageMetaFile))
	for _, p := range metas {
		dir := filepath.Dir(p)
		meta, err := readImageMeta(dir)
		if err != nil || m.staleImage(meta) != "" {
			continue
		}
		img := v1alpha1.DiskImage{
			Namespace: meta.Namespace, Pod: meta.Pod, Container: meta.Container,
			SizeBytes: dirSize(dir), GPUCount: int32(meta.GPUCount), Kept: meta.Keep, CachedBytes: m.cachedBytes(dir),
		}
		if meta.Owner != nil {
			img.Owner = &v1alpha1.ImageOwner{APIVersion: meta.Owner.APIVersion, Kind: meta.Owner.Kind, Name: meta.Owner.Name}
		}
		if !meta.Created.IsZero() {
			t := metav1.NewTime(meta.Created)
			img.CreationTime = &t
		}
		if r := meta.Registry; r != nil {
			img.Registry = &v1alpha1.ImageRegistry{Reference: r.Reference, Digest: r.Digest, Fetched: r.Fetched}
		}
		out = append(out, img)
	}
	return out
}

func dirSize(dir string) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// checkDiskBudget refuses to write a workload whose memory would not fit
// into the disk budget next to the images already there.
func (m *Manager) checkDiskBudget(namespace string, cs []*container) error {
	if m.DiskBudget <= 0 && m.NamespaceDiskBudget <= 0 {
		return nil
	}
	need := m.memoryOf(cs)
	if err := m.checkNamespaceBudget(namespace, need); err != nil {
		return err
	}
	if m.DiskBudget <= 0 {
		return nil
	}
	used := dirSize(m.ImageDir)
	if used+need > m.DiskBudget {
		return fmt.Errorf("the disk budget of %s is exhausted: images use %s, the workload needs about %s", bytes(m.DiskBudget), bytes(used), bytes(need))
	}
	return nil
}

// checkNamespaceBudget refuses an image of need bytes that does not fit into
// the budget of its namespace.
func (m *Manager) checkNamespaceBudget(namespace string, need int64) error {
	if m.NamespaceDiskBudget <= 0 {
		return nil
	}
	if used := dirSize(filepath.Join(m.ImageDir, namespace)); used+need > m.NamespaceDiskBudget {
		return fmt.Errorf("the disk budget of %s for the namespace %s is exhausted: its images use %s, this one needs about %s",
			bytes(m.NamespaceDiskBudget), namespace, bytes(used), bytes(need))
	}
	return nil
}

// memoryOf sums the resident memory of the containers' processes. For a
// suspended workload it includes the GPU memory moved into host memory.
func (m *Manager) memoryOf(cs []*container) int64 {
	mem, ok := m.Procs.(MemoryReader)
	if !ok {
		return 0
	}
	var n int64
	for _, c := range cs {
		pids, err := m.Procs.ContainerPIDs(c.ID)
		if err != nil {
			continue
		}
		// Processes of a container share the same files and /dev/shm, so the
		// largest share stands for all.
		var shared int64
		for _, pid := range pids {
			private, common, err := mem.ResidentBytes(pid)
			if err != nil {
				continue
			}
			n += private
			shared = max(shared, common)
		}
		n += shared
	}
	return n
}

// MemoryReader reads the resident memory of a process, its own and what it
// may share with others. checkpoint.Procfs implements it.
type MemoryReader interface {
	ResidentBytes(pid int) (private, shared int64, err error)
}

// ConnectionReader lists the connections of a process from outside its pod.
// Procfs implements it.
type ConnectionReader interface {
	ExternalConnections(pid int) ([]string, error)
}

// connectionWait is how long a kept image waits for connections from
// outside the pod to close before it is written.
var connectionWait = 30 * time.Second

// externalConnections waits until the containers have no connection from
// outside the pod and returns those still open after connectionWait. An
// image with such a connection cannot start another pod: CRIU cannot bind
// the old pod address there.
func (m *Manager) externalConnections(ctx context.Context, cs []*container) []string {
	r, ok := m.Procs.(ConnectionReader)
	if !ok {
		return nil
	}
	deadline := m.now().Add(connectionWait)
	for {
		var open []string
		for _, c := range cs {
			pids, err := m.Procs.ContainerPIDs(c.ID)
			if err != nil || len(pids) == 0 {
				continue
			}
			conns, err := r.ExternalConnections(pids[0])
			if err != nil {
				conns = append(conns, "unknown: "+err.Error())
			}
			open = append(open, conns...)
		}
		if len(open) == 0 || !m.now().Before(deadline) || ctx.Err() != nil {
			return open
		}
		t := time.NewTimer(500 * time.Millisecond)
		select {
		case <-ctx.Done():
			t.Stop()
		case <-t.C:
		}
	}
}

func bytes(n int64) string {
	const gi = 1 << 30
	return fmt.Sprintf("%.1f GiB", float64(n)/gi)
}

// makeRoomInRAM keeps suspended workloads within the RAM budget. If the
// workload about to be suspended would not fit, it writes the workloads that
// have been suspended longest to disk first. Their desired state becomes
// Disk, so they stay there until someone resumes them.
func (m *Manager) makeRoomInRAM(ctx context.Context, key podKey, cs []*container) error {
	if m.RAMBudget <= 0 {
		return nil
	}
	need := m.gpuMemoryOf(cs)
	for {
		used := m.SuspendedMemory()
		if used+need <= m.RAMBudget {
			return nil
		}
		victim, vcs := m.longestSuspended(key)
		if victim == nil || m.diskReady() != "" {
			return fmt.Errorf("the RAM budget of %s is exhausted: suspended workloads use %s, this one needs about %s",
				bytes(m.RAMBudget), bytes(used), bytes(need))
		}
		w, err := m.getWorkload(ctx, *victim)
		if err != nil {
			return err
		}
		w.Spec.State = v1alpha1.WorkloadDisk
		if err := m.Client.Update(ctx, w); err != nil {
			return fmt.Errorf("moving %s/%s to disk to make room in RAM: %w", victim.Namespace, victim.Name, err)
		}
		m.Log.Info("moving the longest suspended workload to disk to make room in RAM", "pod", victim.Namespace+"/"+victim.Name, "for", key.Namespace+"/"+key.Name)
		m.park(ctx, *victim, vcs, w)
		if m.phase(*victim) != v1alpha1.PhaseDisk {
			return fmt.Errorf("the RAM budget of %s is exhausted and writing %s/%s to disk failed", bytes(m.RAMBudget), victim.Namespace, victim.Name)
		}
		_ = m.writeStatus(ctx, *victim, vcs)
	}
}

// longestSuspended returns the suspended workload, other than skip, that has
// been suspended longest, with its containers.
func (m *Manager) longestSuspended(skip podKey) (*podKey, []*container) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *podKey
	var at time.Time
	for k, t := range m.suspended {
		if k == skip || m.phases[k] != v1alpha1.PhaseSuspended || m.orphan(k) {
			continue
		}
		if best == nil || t.Before(at) {
			k := k
			best, at = &k, t
		}
	}
	if best == nil {
		return nil, nil
	}
	var cs []*container
	for _, c := range m.containers {
		if c.Pod == *best {
			cs = append(cs, c)
		}
	}
	return best, cs
}

// orphan reports whether a pod is deleted while its containers still run.
// Callers hold m.mu.
func (m *Manager) orphan(key podKey) bool {
	for _, c := range m.containers {
		if c.Pod == key && c.Orphan {
			return true
		}
	}
	return false
}

// SuspendedMemory is the host memory held by suspended workloads.
func (m *Manager) SuspendedMemory() int64 {
	m.mu.Lock()
	var cs []*container
	for _, c := range m.containers {
		if p := m.phases[c.Pod]; p == v1alpha1.PhaseSuspended || p == v1alpha1.PhaseWaiting {
			cs = append(cs, c)
		}
	}
	m.mu.Unlock()
	return m.memoryOf(cs)
}

// SetGPUMemory records the used memory of every GPU, by UUID. The agent
// calls it after every inventory.
func (m *Manager) SetGPUMemory(used map[string]int64) {
	m.init()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gpuMemory = used
}

// gpuMemoryOf estimates the GPU memory the containers would move into host
// memory: the used memory of their leased GPUs.
func (m *Manager) gpuMemoryOf(cs []*container) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	var n int64
	for _, c := range cs {
		for _, g := range c.Leased {
			n += m.gpuMemory[g]
		}
	}
	return n
}

// Tiers reports the use of the warm and the disk tier.
func (m *Manager) Tiers() (v1alpha1.TierUsage, []v1alpha1.DiskImage) {
	usage := v1alpha1.TierUsage{RAMUsedBytes: m.SuspendedMemory(), RAMBudgetBytes: m.RAMBudget, DiskBudgetBytes: m.DiskBudget}
	var sp tierSpace
	m.space(&sp)
	usage.RAMTotalBytes, usage.RAMAvailableBytes = sp.ramTotal, sp.ramAvailable
	usage.DiskCapacityBytes, usage.DiskAvailableBytes = sp.diskCapacity, sp.diskAvailable
	images := m.Images()
	for _, img := range images {
		usage.DiskUsedBytes += img.SizeBytes
	}
	return usage, images
}

// ImageDirMarker is the file that marks the image directory for Kybernate's
// shim. The shim restores only images below a directory with it; see
// checkImagePath in the shim.
const ImageDirMarker = ".kybernate-images"

// MarkImageDir creates the image directory with the marker, writable only
// by the agent's user.
func MarkImageDir(dir string) error {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if fi.Mode().Perm()&0o022 != 0 {
		if err := os.Chmod(dir, fi.Mode().Perm()&^0o022); err != nil {
			return err
		}
	}
	marker := filepath.Join(dir, ImageDirMarker)
	if err := os.WriteFile(marker, []byte("Kybernate images, see https://github.com/kybernate/kybernate\n"), 0o600); err != nil {
		return err
	}
	return os.Chmod(marker, 0o600)
}
