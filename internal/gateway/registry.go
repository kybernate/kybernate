package gateway

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/gateway/demand"
)

// The registry. A node whose profile equals that of a node that built the
// image of a model fetches the image from the registry instead of building
// it: the gateway names it in the spec of the node's GPUNode, the node
// agent fetches it under the name of the node's build pod, and the
// controller takes it over like a built image.

const (
	// resolveTTL is how long the answer of the registry for a reference is
	// reused.
	resolveTTL = time.Minute
	// fetchRetry is how long a node does not fetch an image again after a
	// fetch failed; it builds instead.
	fetchRetry = 30 * time.Minute
	// pushGrace is how long a node with the same profile waits for a fresh
	// image of another node to reach the registry.
	pushGrace = 5 * time.Minute
	// registryPruneInterval is how often the tags of old templates of a
	// model are deleted at most.
	registryPruneInterval = 2 * time.Minute
)

// fetchState is a fetch of the image of a model on a node.
type fetchState struct {
	ref, hash, pod string
	started        time.Time
	failedUntil    time.Time
}

type resolved struct {
	digest string
	at     time.Time
}

// profileOf returns the hash of the complete profile of a node, or "".
func (c *Controller) profileOf(ctx context.Context, node string) string {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return ""
	}
	if p := n.Status.Profile; p != nil && p.Complete {
		return p.Hash
	}
	return ""
}

// resolve returns the digest of a reference in the registry, or "".
func (c *Controller) resolve(ctx context.Context, ref string) string {
	c.mu.Lock()
	r, ok := c.resolved[ref]
	c.mu.Unlock()
	if ok && time.Since(r.at) < resolveTTL {
		return r.digest
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	digest, err := c.Registry.Resolve(ctx, ref)
	if err != nil {
		c.Log.Warn("asking the registry failed", "reference", ref, "error", err)
	}
	c.mu.Lock()
	if c.resolved == nil {
		c.resolved = map[string]resolved{}
	}
	c.resolved[ref] = resolved{digest: digest, at: time.Now()}
	c.mu.Unlock()
	return digest
}

// Fetchable reports that the registry has the image of the current template
// of the model for the profile of the node, and that no fetch of it failed
// recently.
func (c *Controller) Fetchable(ctx context.Context, m *v1alpha1.Model, node string) bool {
	if c.Registry == nil {
		return false
	}
	hash := templateHash(m)
	c.mu.Lock()
	f := c.fetches[buildKey{client.ObjectKeyFromObject(m), node}]
	c.mu.Unlock()
	if f != nil && f.hash == hash && time.Now().Before(f.failedUntil) {
		return false
	}
	profile := c.profileOf(ctx, node)
	return profile != "" && c.resolve(ctx, c.Registry.ModelRef(m.Namespace, m.Name, hash, profile)) != ""
}

// Fetching reports a fetch running for the model on the node.
func (c *Controller) Fetching(key types.NamespacedName, node string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	f := c.fetches[buildKey{key, node}]
	return f != nil && f.failedUntil.IsZero()
}

// fetchOrWait fetches the image of the current template on a node instead
// of building it, if the registry has it for the node's profile, or waits
// for a node with the same profile that builds it right now. It reports
// whether the node fetches or waits; otherwise it builds.
func (c *Controller) fetchOrWait(ctx context.Context, m *v1alpha1.Model, hash string, ns *v1alpha1.ModelNode) bool {
	if c.Registry == nil {
		return false
	}
	key := client.ObjectKeyFromObject(m)
	bk := buildKey{key, ns.Name}
	setPhase := func(msg string) {
		if ns.Image == "" {
			ns.Phase = v1alpha1.ModelBuilding
		}
		ns.Message = msg
	}
	c.mu.Lock()
	f := c.fetches[bk]
	c.mu.Unlock()
	if f != nil && f.hash == hash {
		if !f.failedUntil.IsZero() {
			if time.Now().Before(f.failedUntil) {
				return false
			}
			c.mu.Lock()
			delete(c.fetches, bk)
			c.mu.Unlock()
		} else {
			t := c.transfer(ctx, ns.Name, m.Namespace, f.pod, f.ref)
			if t == nil || t.Phase != v1alpha1.TransferFailed {
				setPhase("fetching the image from the registry")
				return true
			}
			c.Log.Warn("fetching the image failed, building it", "model", key.String(), "node", ns.Name, "reference", f.ref, "error", t.Message)
			c.mu.Lock()
			f.failedUntil = time.Now().Add(fetchRetry)
			c.mu.Unlock()
			c.setFetch(ctx, ns.Name, v1alpha1.ImageFetch{Namespace: m.Namespace, Pod: f.pod}, false)
			ns.Message = "fetching the image failed: " + t.Message
			return false
		}
	}
	profile := c.profileOf(ctx, ns.Name)
	if profile == "" {
		return false
	}
	ref := c.Registry.ModelRef(m.Namespace, m.Name, hash, profile)
	if c.resolve(ctx, ref) == "" {
		if other := c.sameProfileBuilding(ctx, m, hash, ns.Name, profile); other != "" {
			setPhase("waiting for node " + other + " with the same profile to build the image and push it to the registry")
			return true
		}
		return false
	}
	pod := buildPodName(m, hash, ns.Name)
	if !c.setFetch(ctx, ns.Name, v1alpha1.ImageFetch{Namespace: m.Namespace, Pod: pod, Reference: ref, Model: m.Name, ModelUID: m.UID}, true) {
		return false
	}
	c.mu.Lock()
	if c.fetches == nil {
		c.fetches = map[buildKey]*fetchState{}
	}
	c.fetches[bk] = &fetchState{ref: ref, hash: hash, pod: pod, started: time.Now()}
	c.mu.Unlock()
	c.Log.Info("fetching the image from the registry instead of building it", "model", key.String(), "node", ns.Name, "reference", ref)
	setPhase("fetching the image from the registry")
	return true
}

// fetched ends the fetch of an image the controller took over and records
// its duration.
func (c *Controller) fetched(ctx context.Context, m *v1alpha1.Model, node string, img v1alpha1.DiskImage) {
	key := client.ObjectKeyFromObject(m)
	c.mu.Lock()
	delete(c.fetches, buildKey{key, node})
	c.mu.Unlock()
	if t := c.transfer(ctx, node, img.Namespace, img.Pod, img.Registry.Reference); t != nil && t.Phase == v1alpha1.TransferSucceeded {
		if sec, err := strconv.ParseFloat(t.Seconds, 64); err == nil && sec > 0 {
			c.Router.WithStats(key, func(s *demand.Stats) { s.Fetched(sec) })
		}
	}
	c.setFetch(ctx, node, v1alpha1.ImageFetch{Namespace: img.Namespace, Pod: img.Pod}, false)
}

// transfer returns the transfer of an image a node reports, or nil.
func (c *Controller) transfer(ctx context.Context, node, namespace, pod, ref string) *v1alpha1.ImageTransfer {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
		return nil
	}
	for i := range n.Status.Transfers {
		t := &n.Status.Transfers[i]
		if t.Direction == v1alpha1.TransferFetch && t.Namespace == namespace && t.Pod == pod && t.Reference == ref {
			return t
		}
	}
	return nil
}

// setFetch adds an image to fetch to the spec of a node's GPUNode, or
// removes it, and reports success.
func (c *Controller) setFetch(ctx context.Context, node string, f v1alpha1.ImageFetch, add bool) bool {
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		n := &v1alpha1.GPUNode{}
		if err := c.Client.Get(ctx, types.NamespacedName{Name: node}, n); err != nil {
			return err
		}
		orig := n.DeepCopy()
		list := slices.DeleteFunc(slices.Clone(n.Spec.FetchImages), func(o v1alpha1.ImageFetch) bool {
			return o.Namespace == f.Namespace && o.Pod == f.Pod
		})
		if add {
			list = append(list, f)
		}
		if len(list) == 0 {
			list = nil
		}
		if equality.Semantic.DeepEqual(list, n.Spec.FetchImages) {
			return nil
		}
		n.Spec.FetchImages = list
		return c.Client.Patch(ctx, n, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		c.Log.Warn("changing the images a node fetches failed", "node", node, "image", f.Namespace+"/"+f.Pod, "error", err)
		return false
	}
	return true
}

// sameProfileBuilding returns another node of the model with the same
// profile that is building the image of the current template, or whose
// fresh image is about to be pushed, or "".
func (c *Controller) sameProfileBuilding(ctx context.Context, m *v1alpha1.Model, hash, node, profile string) string {
	for i := range m.Status.Nodes {
		o := &m.Status.Nodes[i]
		if o.Name == node || c.profileOf(ctx, o.Name) != profile {
			continue
		}
		c.mu.Lock()
		building := c.builds[buildKey{client.ObjectKeyFromObject(m), o.Name}] != ""
		c.mu.Unlock()
		if building {
			return o.Name
		}
		if o.Image == "" || o.TemplateHash != hash {
			continue
		}
		n := &v1alpha1.GPUNode{}
		if err := c.Client.Get(ctx, types.NamespacedName{Name: o.Name}, n); err != nil {
			continue
		}
		for _, img := range n.Status.Images {
			if img.Namespace == m.Namespace && img.Pod == o.Image && img.Registry == nil &&
				img.CreationTime != nil && time.Since(img.CreationTime.Time) < pushGrace {
				return o.Name
			}
		}
		for _, t := range n.Status.Transfers {
			if t.Direction == v1alpha1.TransferPush && t.Pod == o.Image && t.Phase == v1alpha1.TransferRunning {
				return o.Name
			}
		}
	}
	return ""
}

// pruneRegistry deletes the tags of older templates of a model from the
// registry once the current template is ready on a node.
func (c *Controller) pruneRegistry(m *v1alpha1.Model, hash string) {
	if c.Registry == nil {
		return
	}
	ready := false
	for _, n := range m.Status.Nodes {
		ready = ready || (n.Phase == v1alpha1.ModelReady && n.TemplateHash == hash)
	}
	key := client.ObjectKeyFromObject(m)
	c.mu.Lock()
	if c.pruned == nil {
		c.pruned = map[types.NamespacedName]time.Time{}
	}
	due := ready && time.Since(c.pruned[key]) > registryPruneInterval
	if due {
		c.pruned[key] = time.Now()
	}
	c.mu.Unlock()
	if !due {
		return
	}
	repo := c.Registry.ModelRepository(m.Namespace, m.Name)
	go func() {
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Minute)
		defer cancel()
		tags, err := c.Registry.Tags(ctx, repo)
		if err != nil {
			c.Log.Warn("listing the images of a model in the registry failed", "model", key.String(), "error", err)
			return
		}
		// Deleting removes the manifest with every tag on it: keep those that
		// a tag of the current template shares.
		current := map[string]bool{}
		for _, t := range tags {
			if strings.HasPrefix(t, hash+"-") {
				if d, err := c.Registry.Resolve(ctx, repo+":"+t); err == nil && d != "" {
					current[d] = true
				}
			}
		}
		for _, t := range tags {
			if strings.HasPrefix(t, hash+"-") {
				continue
			}
			if d, err := c.Registry.Resolve(ctx, repo+":"+t); err != nil || current[d] {
				continue
			}
			if err := c.Registry.Delete(ctx, repo+":"+t); err != nil {
				c.Log.Info("deleting the image of an older template from the registry failed", "model", key.String(), "tag", t, "error", err)
				continue
			}
			c.Log.Info("image of an older template deleted from the registry", "model", key.String(), "tag", t)
		}
	}()
}

// forgetFetches ends the fetches of a deleted model on all nodes. A model of
// the same name created soon after must neither wait for them nor build its
// image because one of them failed.
func (c *Controller) forgetFetches(ctx context.Context, key types.NamespacedName) {
	c.mu.Lock()
	for bk := range c.fetches {
		if bk.model == key {
			delete(c.fetches, bk)
		}
	}
	c.mu.Unlock()
	nodes := &v1alpha1.GPUNodeList{}
	if err := c.Client.List(ctx, nodes); err != nil {
		c.Log.Warn("ending the fetches of a deleted model failed", "model", key.String(), "error", err)
		return
	}
	for i := range nodes.Items {
		for _, f := range nodes.Items[i].Spec.FetchImages {
			if f.Namespace == key.Namespace && f.Model == key.Name {
				c.setFetch(ctx, nodes.Items[i].Name, f, false)
			}
		}
	}
}

// forgetModel deletes the images of a deleted model from the registry. It
// stops as soon as a model of the same name exists again, whose images
// pruneRegistry then looks after. If the gateway is not running when a model
// is deleted, its images stay; a retention rule of the registry covers them.
func (c *Controller) forgetModel(ctx context.Context, key types.NamespacedName) {
	if c.Registry == nil {
		return
	}
	c.forgetFetches(ctx, key)
	repo := c.Registry.ModelRepository(key.Namespace, key.Name)
	c.mu.Lock()
	delete(c.pruned, key)
	// The registry's answers for the model are stale now. A model of the
	// same name created soon after must ask again, also for an image that
	// was not there a minute ago.
	for ref := range c.resolved {
		if strings.HasPrefix(ref, repo+":") {
			delete(c.resolved, ref)
		}
	}
	c.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(c.ctx, 5*time.Minute)
		defer cancel()
		tags, err := c.Registry.Tags(ctx, repo)
		if err != nil {
			c.Log.Warn("listing the images of a deleted model in the registry failed", "model", key.String(), "error", err)
			return
		}
		for _, t := range tags {
			if err := c.Client.Get(ctx, key, &v1alpha1.Model{}); !apierrors.IsNotFound(err) {
				return
			}
			if err := c.Registry.Delete(ctx, repo+":"+t); err != nil {
				c.Log.Info("deleting the image of a deleted model from the registry failed", "model", key.String(), "tag", t, "error", err)
				continue
			}
			c.Log.Info("image of a deleted model deleted from the registry", "model", key.String(), "tag", t)
		}
	}()
}
