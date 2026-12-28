package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/nri/pkg/api"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/registry"
)

// Migration of stateful workloads. A workload with spec.state Exported is
// written to disk and pushed to the registry. A Lease in its namespace
// records the artifact and is taken by exactly one pod: either a new pod
// with the annotation kybernate.io/migrate-from, which then continues the
// workload, on this or another node with the same profile, or the source
// pod itself, which cancels the migration. Whoever holds the Lease holds the
// workload; the other side is fenced.
//
// A pod that took the Lease may be deleted before the workload ran in it. The
// exported state is then still the latest one, so another pod, or the source,
// may take the Lease over. Before the first process continues, the agent
// marks the Lease as started: from then on nobody else continues the export,
// not even a restarted container of the same pod, which starts fresh. The
// Lease stays as long as the source or the new pod exists.

const (
	// AnnotationMigrateFrom on a pod names the pod of the same namespace
	// whose exported workload it continues. The value self names a pod of
	// the same name, such as a pod of a StatefulSet created anew; without an
	// export such a pod starts fresh.
	AnnotationMigrateFrom = "kybernate.io/migrate-from"
	// MigrateFromSelf is the value of AnnotationMigrateFrom for a pod that
	// continues the export of a pod of its own name.
	MigrateFromSelf = "self"

	// Annotations of the migration Lease. The namespace's own users can
	// change them, so the agent accepts only a reference that belongs to the
	// namespace, the source pod and its UID: a pod continues only exports of
	// its own namespace.
	annotationReference = "kybernate.io/reference"
	annotationDigest    = "kybernate.io/digest"
	annotationProfile   = "kybernate.io/profile"
	annotationSourceUID = "kybernate.io/source-uid"
	annotationTakenBy   = "kybernate.io/taken-by"
	annotationStarted   = "kybernate.io/started"

	// LabelMigration marks the migration Leases.
	LabelMigration = "kybernate.io/migration"

	// leaseCall bounds the API calls during CreateContainer.
	leaseCall = 2 * time.Second
	// registryCall bounds deleting an artifact in the registry.
	registryCall = time.Minute
)

// migration is a workload continued from an export.
type migration struct {
	source string // namespace/name of the source pod
	ref    string // artifact, deleted once the workload runs
	image  string // name of the image on this node
	// started tells that the workload runs, or ran, in the new pod.
	started bool
}

// MigrationLeaseName is the name of the Lease of the export of a pod.
func MigrationLeaseName(pod string) string {
	name := "kybernate-migration-" + pod
	if len(name) <= 253 {
		return name
	}
	sum := sha256.Sum256([]byte(pod))
	return "kybernate-migration-" + pod[:200] + "-" + hex.EncodeToString(sum[:])[:12]
}

// exportImageName is the name of the image of an export on the node that
// fetches it. The export ID keeps the exports of a pod apart.
func exportImageName(pod, uid, id string) string {
	return pod + "-" + shortUID(uid) + id
}

// exportIDPattern is the part of a reference that tells the exports of a pod
// apart.
var exportIDPattern = regexp.MustCompile(`^(-[a-z0-9]{1,16})?$`)

// uidPattern is what a pod UID may contain; it keeps a source UID read from
// a migration Lease out of paths and references.
var uidPattern = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

// exportRef is the reference of the exports of a pod with the given UID,
// without the ID of the export.
func (m *Manager) exportRef(namespace, pod, uid string) string {
	return m.Registry.WorkloadRef(namespace, pod, shortUID(uid))
}

// newExportRef is the reference of a new export. Every export has its own: an
// earlier one that could not be deleted is never mistaken for it.
func (m *Manager) newExportRef(namespace, pod, uid string) string {
	return m.exportRef(namespace, pod, uid) + "-" + strconv.FormatInt(m.now().UnixMilli(), 36)
}

// exportID returns the ID in the reference of a Lease, if the reference
// belongs to an export of the pod.
func (m *Manager) exportID(ref, namespace, pod, uid string) (string, error) {
	id, ok := strings.CutPrefix(ref, m.exportRef(namespace, pod, uid))
	if !ok || !exportIDPattern.MatchString(id) {
		return "", fmt.Errorf("the migration Lease names %q, which is no export of pod %s/%s", ref, namespace, pod)
	}
	return id, nil
}

func shortUID(uid string) string {
	u := strings.ReplaceAll(uid, "-", "")
	return u[:min(len(u), 12)]
}

// export pushes a workload on disk to the registry and records it in a
// Lease nobody holds yet. It runs in the background; the phase is Exporting
// meanwhile and Exported afterwards.
func (m *Manager) export(ctx context.Context, key podKey, cs []*container) {
	if m.Registry == nil {
		m.setPhase(key, v1alpha1.PhaseDisk, "the workload cannot be exported: no registry is configured for Kybernate")
		return
	}
	hash, err := m.profileHash()
	if err != nil {
		m.setPhase(key, v1alpha1.PhaseDisk, "the workload cannot be exported: "+err.Error())
		return
	}
	m.mu.Lock()
	if m.exporting[key] {
		m.mu.Unlock()
		return
	}
	m.exporting[key] = true
	m.mu.Unlock()
	m.setPhase(key, v1alpha1.PhaseExporting, "")
	uid := string(key.UID)
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.exporting, key)
			m.mu.Unlock()
			m.Kick()
		}()
		start := m.now()
		ref := m.newExportRef(key.Namespace, key.Name, uid)
		podDir := filepath.Join(m.ImageDir, key.Namespace, key.Name)
		res, err := m.push(ctx, podDir, ref, key.Namespace, key.Name, map[string]string{registry.AnnotationProfile: hash})
		if err == nil {
			err = m.offer(ctx, key, uid, ref, res.Digest, hash)
		}
		if errors.Is(err, errTaken) {
			m.setPhase(key, v1alpha1.PhaseExported, err.Error())
			m.Log.Warn("another pod continues the workload already", "pod", key.String(), "error", err)
			m.deleteArtifact(ref)
			return
		}
		if err != nil {
			m.setPhase(key, v1alpha1.PhaseDisk, "exporting the workload failed: "+err.Error())
			m.Log.Warn("exporting a workload failed", "pod", key.Namespace+"/"+key.Name, "error", err)
			return
		}
		exp := &v1alpha1.WorkloadExport{Reference: ref, Digest: res.Digest, Profile: hash, SizeBytes: dirSize(podDir), Seconds: seconds(m.now().Sub(start))}
		m.mu.Lock()
		m.exports[key] = exp
		m.mu.Unlock()
		m.setPhase(key, v1alpha1.PhaseExported, "")
		m.Log.Info("workload exported", "pod", key.Namespace+"/"+key.Name, "reference", ref, "seconds", exp.Seconds)
	}()
}

// errTaken reports a workload that another pod continues.
var errTaken = errors.New("another pod took the workload already")

// offer creates or resets the Lease of an export, unless another pod took
// the workload already.
func (m *Manager) offer(ctx context.Context, key podKey, uid, ref, digest, profile string) error {
	l := &coordinationv1.Lease{}
	name := MigrationLeaseName(key.Name)
	err := m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: name}, l)
	ann := map[string]string{annotationReference: ref, annotationDigest: digest, annotationProfile: profile, annotationSourceUID: uid}
	if apierrors.IsNotFound(err) {
		l = &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: name,
			Labels: map[string]string{LabelMigration: "true"}, Annotations: ann}}
		return m.Client.Create(ctx, l)
	}
	if err != nil {
		return err
	}
	old := ""
	if l.Annotations[annotationSourceUID] == uid {
		if free, err := m.free(ctx, l, uid); err != nil {
			return err
		} else if !free {
			return fmt.Errorf("%w: %s", errTaken, l.Annotations[annotationTakenBy])
		}
		if r := l.Annotations[annotationReference]; r != ref {
			if _, err := m.exportID(r, key.Namespace, key.Name, uid); err == nil {
				old = r
			}
		}
	}
	l.Annotations, l.Spec.HolderIdentity, l.Spec.AcquireTime, l.OwnerReferences = ann, nil, nil, nil
	if err := m.Client.Update(ctx, l); err != nil {
		return err
	}
	if old != "" {
		m.deleteArtifact(old)
	}
	return nil
}

// free reports whether uid may take the Lease: nobody holds it, uid does
// itself, or the pod that took it is gone and the workload never ran in it.
func (m *Manager) free(ctx context.Context, l *coordinationv1.Lease, uid string) (bool, error) {
	h := holder(l)
	if h == "" || h == uid {
		return true, nil
	}
	if l.Annotations[annotationStarted] != "" {
		return false, nil
	}
	_, name, _ := strings.Cut(l.Annotations[annotationTakenBy], "/")
	if name == "" {
		return false, nil
	}
	pod := &corev1.Pod{}
	err := m.Client.Get(ctx, types.NamespacedName{Namespace: l.Namespace, Name: name}, pod)
	switch {
	case apierrors.IsNotFound(err):
		return true, nil
	case err != nil:
		return false, fmt.Errorf("checking the pod that took the workload: %w", err)
	}
	return string(pod.UID) != h, nil
}

// offered reports whether the pod has an export that is not cancelled, so
// that another pod may continue its workload.
func (m *Manager) offered(ctx context.Context, key podKey) (bool, error) {
	if m.Registry == nil {
		return false, nil
	}
	l := &coordinationv1.Lease{}
	err := m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: MigrationLeaseName(key.Name)}, l)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return l.Annotations[annotationSourceUID] == string(key.UID) && holder(l) != string(key.UID), nil
}

// deleteArtifact deletes an export in the registry, in the background.
func (m *Manager) deleteArtifact(ref string) {
	if m.Registry == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), registryCall)
		defer cancel()
		if err := m.Registry.Delete(ctx, ref); err != nil {
			m.Log.Info("the artifact of an exported workload stays in the registry", "reference", ref, "error", err)
		}
	}()
}

func holder(l *coordinationv1.Lease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

// takeBack lets an exported workload run again in its own pod: it takes
// the Lease itself, unless another pod has, and drops the export. The Lease
// then goes with the pod. It returns false with the phase set if the workload
// belongs to another pod, or if that cannot be told.
func (m *Manager) takeBack(ctx context.Context, key podKey) bool {
	uid := string(key.UID)
	refuse := func(msg string) bool {
		m.setPhase(key, v1alpha1.PhaseExported, msg)
		return false
	}
	l := &coordinationv1.Lease{}
	err := m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: MigrationLeaseName(key.Name)}, l)
	switch {
	case apierrors.IsNotFound(err):
		return refuse("the migration Lease of the workload is gone, so another pod may have continued it; it cannot run in this pod any more, delete the pod")
	case err != nil:
		return refuse("reading the migration Lease failed: " + err.Error())
	case l.Annotations[annotationSourceUID] != uid:
		return refuse("the migration Lease belongs to another pod of this name; the workload cannot run in this pod any more, delete the pod")
	}
	free, err := m.free(ctx, l, uid)
	if err != nil {
		return refuse("taking the workload back failed: " + err.Error())
	}
	if !free {
		return refuse(fmt.Sprintf("pod %s continues the workload; it cannot run in this pod any more", l.Annotations[annotationTakenBy]))
	}
	if holder(l) != uid {
		l.Spec.HolderIdentity = ptr.To(uid)
		l.Spec.AcquireTime = &metav1.MicroTime{Time: m.now()}
		l.Annotations[annotationTakenBy] = key.String()
		l.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: key.Name, UID: key.UID}}
		if err := m.Client.Update(ctx, l); err != nil {
			return refuse("taking the workload back failed: " + err.Error())
		}
		if m.Registry != nil {
			if ref := l.Annotations[annotationReference]; ref != "" {
				if _, err := m.exportID(ref, key.Namespace, key.Name, uid); err == nil {
					m.deleteArtifact(ref)
				}
			}
		}
	}
	m.mu.Lock()
	m.exports[key] = nil
	m.mu.Unlock()
	m.setPhase(key, v1alpha1.PhaseDisk, "")
	m.Log.Info("export cancelled, the workload stays in its pod", "pod", key.String())
	return true
}

// takenBy reports the pod that continues an exported workload, or "".
func (m *Manager) takenBy(ctx context.Context, key podKey, uid types.UID) string {
	l := &coordinationv1.Lease{}
	if err := m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: MigrationLeaseName(key.Name)}, l); err != nil {
		return ""
	}
	if l.Annotations[annotationSourceUID] != string(uid) || holder(l) == string(uid) {
		return ""
	}
	return l.Annotations[annotationTakenBy]
}

// migrateFrom prepares a new container of a pod with the annotation
// kybernate.io/migrate-from. It takes the Lease of the export, fetches the
// workload from the registry and restores it. While the image is still
// being fetched it fails, and the kubelet tries again. It returns false if
// the pod starts fresh.
func (m *Manager) migrateFrom(ctx context.Context, pod *corev1.Pod, c *container, adj *api.ContainerAdjustment) (bool, error) {
	from := pod.Annotations[AnnotationMigrateFrom]
	if from == "" {
		return false, nil
	}
	self := from == MigrateFromSelf
	if self {
		from = pod.Name
	}
	if !namePattern.MatchString(from) {
		return true, fmt.Errorf("invalid pod name %q in the annotation %s", from, AnnotationMigrateFrom)
	}
	if m.Registry == nil {
		return true, errors.New("the pod continues an exported workload, but no registry is configured for Kybernate")
	}
	cctx, cancel := context.WithTimeout(ctx, leaseCall)
	defer cancel()
	l := &coordinationv1.Lease{}
	err := m.Client.Get(cctx, types.NamespacedName{Namespace: pod.Namespace, Name: MigrationLeaseName(from)}, l)
	switch {
	case apierrors.IsNotFound(err) && self:
		return false, nil
	case apierrors.IsNotFound(err):
		return true, fmt.Errorf("pod %s/%s has not exported its workload (yet); the kubelet tries again", pod.Namespace, from)
	case err != nil:
		return true, fmt.Errorf("reading the migration Lease: %w", err)
	}
	uid := string(pod.UID)
	started := l.Annotations[annotationStarted] != ""
	switch h := holder(l); {
	case self && l.Annotations[annotationSourceUID] == uid:
		// The pod's own export, the pod was not recreated.
		return false, nil
	case h == uid && started:
		// The workload ran in this pod already. Its image is older than what
		// the container did since, so a restarted container starts fresh.
		m.Log.Info("the workload continued in this pod before, the restarted container starts fresh", "pod", pod.Namespace+"/"+pod.Name, "container", c.Name)
		return false, nil
	case self && started:
		// An earlier pod of this name continued it, and is gone.
		return false, nil
	case self && h != "" && h == l.Annotations[annotationSourceUID]:
		// The source took its workload back.
		return false, nil
	}
	free, err := m.free(cctx, l, uid)
	if err != nil {
		return true, err
	}
	if !free {
		return true, fmt.Errorf("the workload of pod %s/%s is continued by pod %s already", pod.Namespace, from, l.Annotations[annotationTakenBy])
	}
	hash, err := m.profileHash()
	if err != nil {
		return true, err
	}
	if p := l.Annotations[annotationProfile]; p != hash {
		return true, fmt.Errorf("the workload of pod %s/%s was written on a node with the profile %q; this node has %q", pod.Namespace, from, p, hash)
	}
	source := l.Annotations[annotationSourceUID]
	if !uidPattern.MatchString(source) {
		return true, fmt.Errorf("invalid source UID %q in the migration Lease of pod %s/%s", source, pod.Namespace, from)
	}
	ref := l.Annotations[annotationReference]
	id, err := m.exportID(ref, pod.Namespace, from, source)
	if err != nil {
		return true, err
	}
	if holder(l) != uid {
		l.Spec.HolderIdentity = ptr.To(uid)
		l.Spec.AcquireTime = &metav1.MicroTime{Time: m.now()}
		l.Annotations[annotationTakenBy] = pod.Namespace + "/" + pod.Name
		// No owner: the export must outlive a pod it never ran in.
		l.OwnerReferences = nil
		if err := m.Client.Update(cctx, l); err != nil {
			return true, fmt.Errorf("taking the migration Lease: %w", err)
		}
		m.Log.Info("took an exported workload", "pod", pod.Namespace+"/"+pod.Name, "from", from)
	}
	name := exportImageName(from, source, id)
	if !namePattern.MatchString(name) {
		return true, fmt.Errorf("invalid image name %q for the workload of pod %s/%s", name, pod.Namespace, from)
	}
	dir := m.imageDir(pod.Namespace, name, c.Name)
	meta, err := readImageMeta(dir)
	if err != nil {
		m.fetchExport(pod, ref, name)
		return true, fmt.Errorf("fetching the workload of pod %s/%s from the registry; the kubelet tries again", pod.Namespace, from)
	}
	if meta.ForUID != pod.UID {
		// Fetched for a pod that is gone; the image now goes with this one.
		meta.For, meta.ForUID = pod.Name, pod.UID
		if err := writeImageMeta(dir, meta); err != nil {
			return true, err
		}
	}
	if err := m.restoreImage(ctx, pod, c, adj, name); err != nil {
		return true, err
	}
	m.mu.Lock()
	m.migrated[keyOf(pod)] = migration{source: pod.Namespace + "/" + from, ref: ref, image: name}
	m.mu.Unlock()
	return true, nil
}

// fetchExport fetches an exported workload in the background, once.
func (m *Manager) fetchExport(pod *corev1.Pod, ref, name string) {
	key := podKey{Namespace: pod.Namespace, Name: name}
	m.mu.Lock()
	if m.exporting[key] {
		m.mu.Unlock()
		return
	}
	m.exporting[key] = true
	m.mu.Unlock()
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.exporting, key)
			m.mu.Unlock()
		}()
		_ = m.fetch(context.Background(), ref, pod.Namespace, name, func(meta *imageMeta) {
			meta.PodUID, meta.Owner, meta.For, meta.ForUID = "", nil, pod.Name, pod.UID
		})
	}()
}

// startMigrated marks the export a workload continues as started, before its
// first process runs. It fails if another pod has taken the export meanwhile.
func (m *Manager) startMigrated(ctx context.Context, key podKey, cs []*container, w *v1alpha1.GPUWorkload) error {
	m.mu.Lock()
	fromImage := slices.ContainsFunc(cs, func(c *container) bool { return c.Devices != nil })
	mg := m.migrated[key]
	m.mu.Unlock()
	if !fromImage || mg.started {
		return nil
	}
	pod, err := m.getPod(ctx, key.Namespace, key.Name, key.UID)
	if err != nil {
		return err
	}
	from := pod.Annotations[AnnotationMigrateFrom]
	if from == "" {
		return nil
	}
	if from == MigrateFromSelf {
		from = pod.Name
	}
	l := &coordinationv1.Lease{}
	err = m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: MigrationLeaseName(from)}, l)
	if apierrors.IsNotFound(err) && w.Status.LastResumeSeconds != "" {
		// It ran here before the agent restarted; the Lease was deleted since.
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the migration Lease: %w", err)
	}
	if holder(l) != string(key.UID) {
		return fmt.Errorf("the export of pod %s/%s now belongs to pod %s; delete this pod", key.Namespace, from, l.Annotations[annotationTakenBy])
	}
	if l.Annotations[annotationStarted] == "" {
		l.Annotations[annotationStarted] = m.now().UTC().Format(time.RFC3339)
		// Kubernetes deletes the Lease once both pods are gone. Until then it
		// keeps the source from running again.
		l.OwnerReferences = []metav1.OwnerReference{
			{APIVersion: "v1", Kind: "Pod", Name: from, UID: types.UID(l.Annotations[annotationSourceUID])},
			{APIVersion: "v1", Kind: "Pod", Name: key.Name, UID: key.UID},
		}
		if err := m.Client.Update(ctx, l); err != nil {
			return fmt.Errorf("marking the migration Lease as started: %w", err)
		}
	}
	mg.started, mg.source = true, key.Namespace+"/"+from
	if ref := l.Annotations[annotationReference]; mg.ref == "" && m.Registry != nil {
		if id, err := m.exportID(ref, key.Namespace, from, l.Annotations[annotationSourceUID]); err == nil {
			mg.ref, mg.image = ref, exportImageName(from, l.Annotations[annotationSourceUID], id)
		}
	}
	m.mu.Lock()
	m.migrated[key] = mg
	m.mu.Unlock()
	return nil
}

// migrationDone deletes the artifact of a workload that runs again in its
// new pod. The image on the node stays with the pod.
func (m *Manager) migrationDone(key podKey) {
	m.mu.Lock()
	mg, ok := m.migrated[key]
	ref := mg.ref
	if ok && ref != "" {
		mg.ref = ""
		m.migrated[key] = mg
	}
	m.mu.Unlock()
	if ref == "" || m.Registry == nil {
		return
	}
	m.deleteArtifact(ref)
}
