package workload

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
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
	// change them, so the agent uses only the source UID and the profile, and
	// derives the reference from the namespace, the source pod and its UID:
	// a pod continues only exports of its own namespace.
	annotationReference = "kybernate.io/reference"
	annotationDigest    = "kybernate.io/digest"
	annotationProfile   = "kybernate.io/profile"
	annotationSourceUID = "kybernate.io/source-uid"
	annotationTakenBy   = "kybernate.io/taken-by"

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
// fetches it.
func exportImageName(pod, uid string) string {
	return pod + "-" + shortUID(uid)
}

// uidPattern is what a pod UID may contain; it keeps a source UID read from
// a migration Lease out of paths and references.
var uidPattern = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

// exportRef is the reference of the export of a pod with the given UID.
func (m *Manager) exportRef(namespace, pod, uid string) string {
	return m.Registry.WorkloadRef(namespace, pod, shortUID(uid))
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
	uid := string(cs[0].PodUID)
	go func() {
		defer func() {
			m.mu.Lock()
			delete(m.exporting, key)
			m.mu.Unlock()
			m.Kick()
		}()
		start := m.now()
		ref := m.exportRef(key.Namespace, key.Name, uid)
		podDir := filepath.Join(m.ImageDir, key.Namespace, key.Name)
		res, err := m.push(ctx, podDir, ref, key.Namespace, key.Name, map[string]string{registry.AnnotationProfile: hash})
		if err == nil {
			err = m.offer(ctx, key, uid, ref, res.Digest, hash)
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
	if h := holder(l); h != "" && h != uid && l.Annotations[annotationSourceUID] == uid {
		return fmt.Errorf("pod %s took the workload already", l.Annotations[annotationTakenBy])
	}
	l.Annotations, l.Spec.HolderIdentity, l.OwnerReferences = ann, nil, nil
	return m.Client.Update(ctx, l)
}

func holder(l *coordinationv1.Lease) string {
	if l.Spec.HolderIdentity == nil {
		return ""
	}
	return *l.Spec.HolderIdentity
}

// takeBack lets an exported workload run again in its own pod: it takes
// the Lease itself, unless another pod has, and drops the export. It
// returns false with the phase set if the workload belongs to another pod.
func (m *Manager) takeBack(ctx context.Context, key podKey, cs []*container) bool {
	uid := string(cs[0].PodUID)
	l := &coordinationv1.Lease{}
	err := m.Client.Get(ctx, types.NamespacedName{Namespace: key.Namespace, Name: MigrationLeaseName(key.Name)}, l)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		m.setPhase(key, v1alpha1.PhaseExported, "reading the migration Lease failed: "+err.Error())
		return false
	case l.Annotations[annotationSourceUID] != uid:
		// The Lease of an export of another pod of this name.
	case holder(l) != "" && holder(l) != uid:
		m.setPhase(key, v1alpha1.PhaseExported, fmt.Sprintf("pod %s continues the workload; it cannot run in this pod any more", l.Annotations[annotationTakenBy]))
		return false
	default:
		l.Spec.HolderIdentity = ptr.To(uid)
		if err := m.Client.Update(ctx, l); err != nil {
			m.setPhase(key, v1alpha1.PhaseExported, "taking the workload back failed: "+err.Error())
			return false
		}
		_ = m.Client.Delete(ctx, l)
		if m.Registry != nil {
			ref := m.exportRef(key.Namespace, key.Name, uid)
			go func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryCall)
				defer cancel()
				_ = m.Registry.Delete(ctx, ref)
			}()
		}
	}
	m.mu.Lock()
	m.exports[key] = nil
	m.mu.Unlock()
	m.setPhase(key, v1alpha1.PhaseDisk, "")
	m.Log.Info("export cancelled, the workload stays in its pod", "pod", key.Namespace+"/"+key.Name)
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
	if self && l.Annotations[annotationSourceUID] == uid {
		// The pod's own export, the pod was not recreated.
		return false, nil
	}
	if h := holder(l); h != "" && h != uid {
		if self && l.Annotations[annotationSourceUID] == h {
			// The source took its workload back.
			return false, nil
		}
		return true, fmt.Errorf("the workload of pod %s/%s is continued by pod %s already", pod.Namespace, from, l.Annotations[annotationTakenBy])
	}
	hash, err := m.profileHash()
	if err != nil {
		return true, err
	}
	if p := l.Annotations[annotationProfile]; p != hash {
		return true, fmt.Errorf("the workload of pod %s/%s was written on a node with the profile %q; this node has %q", pod.Namespace, from, p, hash)
	}
	if holder(l) == "" {
		l.Spec.HolderIdentity = ptr.To(uid)
		l.Spec.AcquireTime = &metav1.MicroTime{Time: m.now()}
		l.Annotations[annotationTakenBy] = pod.Namespace + "/" + pod.Name
		l.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}}
		if err := m.Client.Update(cctx, l); err != nil {
			return true, fmt.Errorf("taking the migration Lease: %w", err)
		}
		m.Log.Info("took an exported workload", "pod", pod.Namespace+"/"+pod.Name, "from", from)
	}
	source := l.Annotations[annotationSourceUID]
	if !uidPattern.MatchString(source) {
		return true, fmt.Errorf("invalid source UID %q in the migration Lease of pod %s/%s", source, pod.Namespace, from)
	}
	ref := m.exportRef(pod.Namespace, from, source)
	name := exportImageName(from, source)
	if !namePattern.MatchString(name) {
		return true, fmt.Errorf("invalid image name %q for the workload of pod %s/%s", name, pod.Namespace, from)
	}
	if _, err := readImageMeta(m.imageDir(pod.Namespace, name, c.Name)); err != nil {
		m.fetchExport(pod, ref, name)
		return true, fmt.Errorf("fetching the workload of pod %s/%s from the registry; the kubelet tries again", pod.Namespace, from)
	}
	if err := m.restoreImage(pod, c, adj, name); err != nil {
		return true, err
	}
	m.mu.Lock()
	m.migrated[podKey{pod.Namespace, pod.Name}] = migration{source: pod.Namespace + "/" + from, ref: ref, image: name}
	m.mu.Unlock()
	return true, nil
}

// fetchExport fetches an exported workload in the background, once.
func (m *Manager) fetchExport(pod *corev1.Pod, ref, name string) {
	key := podKey{pod.Namespace, name}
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
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), registryCall)
		defer cancel()
		if err := m.Registry.Delete(ctx, ref); err != nil {
			m.Log.Info("the artifact of a migrated workload stays in the registry", "reference", ref, "error", err)
		}
	}()
}
