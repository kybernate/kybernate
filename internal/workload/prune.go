package workload

import (
	"context"
	"os"
	"path/filepath"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// PruneInterval is how often the node agent looks for kept images that are
// no longer needed.
const PruneInterval = time.Minute

// supersededAge is how old an image must be before it is deleted for being
// superseded by another image of its owner. It gives the owner time to
// record a new image whose record failed, see the Model controller.
const supersededAge = 5 * time.Minute

// RunImagePruner deletes kept images that are no longer needed, every
// interval, until ctx ends.
func (m *Manager) RunImagePruner(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		m.PruneImages(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PruneImages deletes stale images, see staleImage, unless their source pod
// still exists, and the kept images that nothing needs any more:
//
//   - the namespace of the image is gone, so no pod can restore from it;
//   - the image was written from a pod of a Model, and that Model is gone;
//   - the Model is ready on this node with another image, or no longer runs
//     on this node, and the image is older than supersededAge.
//
// An image stays as long as its source pod exists or a pod on this node
// restores from it. Images that are not kept go with their pod anyway.
func (m *Manager) PruneImages(ctx context.Context) {
	if m.ImageDir == "" || m.Client == nil {
		return
	}
	metas, _ := filepath.Glob(filepath.Join(m.ImageDir, "*", "*", "*", imageMetaFile))
	for _, p := range metas {
		dir := filepath.Dir(p)
		im, err := readImageMeta(dir)
		if err != nil {
			continue
		}
		if why := m.staleImage(im); why != "" {
			// Pods restoring from it fail anyway; only a pod that wrote
			// it may still read it back, its processes never left the node.
			if _, err := m.getPod(ctx, im.Namespace, im.Pod, im.PodUID); err == nil || !apierrors.IsNotFound(err) {
				continue
			}
			m.pruneImage(dir, im, "it is stale: "+why)
			continue
		}
		if !im.Keep {
			continue
		}
		reason := m.unneeded(ctx, im)
		if reason == "" || m.inUse(ctx, im) {
			continue
		}
		m.pruneImage(dir, im, reason)
	}
}

// pruneImage deletes the image in dir for reason.
func (m *Manager) pruneImage(dir string, im *imageMeta, reason string) {
	if err := removeImage(dir); err != nil {
		m.Log.Warn("deleting an image failed", "dir", dir, "error", err)
		return
	}
	_ = os.Remove(filepath.Dir(dir))
	_ = os.Remove(filepath.Dir(filepath.Dir(dir)))
	m.Log.Info("image deleted", "image", im.Namespace+"/"+im.Pod, "container", im.Container, "reason", reason)
	m.changed()
}

// unneeded tells why a kept image is no longer needed, or returns "" if it
// is, or if that cannot be told.
func (m *Manager) unneeded(ctx context.Context, im *imageMeta) string {
	ns := &corev1.Namespace{}
	if err := m.Client.Get(ctx, types.NamespacedName{Name: im.Namespace}, ns); err != nil {
		if apierrors.IsNotFound(err) {
			return "its namespace is gone"
		}
		return ""
	}
	if im.For != "" {
		// An exported workload goes with the pod that continues it.
		if _, err := m.getPod(ctx, im.Namespace, im.For, im.ForUID); apierrors.IsNotFound(err) {
			return "the pod that continued its workload is gone"
		}
		return ""
	}
	o := im.Owner
	if o == nil || o.Kind != "Model" || o.APIVersion != v1alpha1.GroupVersion.String() {
		return ""
	}
	model := &v1alpha1.Model{}
	if err := m.Client.Get(ctx, types.NamespacedName{Namespace: im.Namespace, Name: o.Name}, model); err != nil {
		if apierrors.IsNotFound(err) && !meta.IsNoMatchError(err) {
			return "its model is gone"
		}
		return ""
	}
	if model.UID != o.UID {
		return "its model is gone"
	}
	if m.now().Sub(im.Created) < supersededAge || model.Status.Phase == "" {
		return ""
	}
	// Every node has its own image of a model.
	for _, n := range model.Status.Nodes {
		if n.Name != m.NodeName {
			continue
		}
		if n.Phase == v1alpha1.ModelReady && n.Image != "" && n.Image != im.Pod {
			return "its model uses the image " + n.Image + " on this node"
		}
		return ""
	}
	return "its model no longer runs on this node"
}

// inUse reports whether the source pod of an image still exists or a pod
// on this node restores from it.
func (m *Manager) inUse(ctx context.Context, im *imageMeta) bool {
	if _, err := m.getPod(ctx, im.Namespace, im.Pod, im.PodUID); err == nil || !apierrors.IsNotFound(err) {
		return true
	}
	var r client.Reader = m.Client
	if m.Pods != nil {
		r = m.Pods
	}
	pods := &corev1.PodList{}
	if err := r.List(ctx, pods, client.InNamespace(im.Namespace)); err != nil {
		return true
	}
	for i := range pods.Items {
		p := &pods.Items[i]
		if p.Spec.NodeName != m.NodeName || p.Status.Phase == corev1.PodSucceeded || p.Status.Phase == corev1.PodFailed {
			continue
		}
		if p.Annotations[AnnotationRestoreFrom] == im.Pod {
			return true
		}
	}
	return false
}
