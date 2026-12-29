package gateway

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
	"github.com/kybernate/kybernate/internal/build"
	"github.com/kybernate/kybernate/internal/gateway/demand"
)

// missingImage is an image a node no longer lists, and since when.
type missingImage struct {
	image string
	since time.Time
}

// imageGoneGrace is how long the image of a node may be missing from its
// GPUNode before it counts as gone. The node agent lists its images at least
// every minute, and a fresh image may not be listed yet.
var imageGoneGrace = 2 * time.Minute

// buildKey is the build of a model on one node.
type buildKey struct {
	model types.NamespacedName
	node  string
}

// buildFailure is a failed build of a generation of a model. It is tried
// again after a backoff, because builds also fail for passing reasons such
// as a slow API server.
type buildFailure struct {
	generation int64
	count      int
	retry      time.Time
}

// buildBackoff is the wait before the first retry of a failed build; it
// doubles up to 30 minutes.
var buildBackoff = time.Minute

// buildNodes are the nodes that should have an image of the current
// template: with Everywhere all available ones; with OnDemand those that had
// an image or a build, those the scheduler chose, and one node while no
// node has an image.
func (c *Controller) buildNodes(m *v1alpha1.Model, nodes []placed, pods []corev1.Pod) map[string]bool {
	key := client.ObjectKeyFromObject(m)
	want := map[string]bool{}
	some := false
	for _, n := range nodes {
		if n.Unavailable != "" {
			continue
		}
		ns := nodeStatus(m, n.Name)
		switch {
		case m.Spec.Placement.Images == v1alpha1.ImagesEverywhere,
			ns != nil && ns.Image != "",
			c.Activator.BuildWanted(key, n.Name):
			want[n.Name] = true
		}
		for i := range pods {
			if roleOf(&pods[i]) == v1alpha1.RoleBuild && pods[i].Spec.NodeName == n.Name && !podGone(&pods[i]) {
				want[n.Name] = true
			}
		}
		some = some || want[n.Name]
	}
	if !some {
		if n := firstBuildNode(nodes); n != "" {
			want[n] = true
		}
	}
	return want
}

// firstBuildNode is the available node with the most free pool GPUs.
func firstBuildNode(nodes []placed) string {
	best := -1
	for i, n := range nodes {
		if n.Unavailable == "" && (best < 0 || n.Free > nodes[best].Free) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return nodes[best].Name
}

// reconcileBuild keeps the image of one node: it records the image once a
// build is done, starts a build when the node should have an image of the
// current template, and ends pods of older templates on the node.
func (c *Controller) reconcileBuild(ctx context.Context, m *v1alpha1.Model, hash string, ns *v1alpha1.ModelNode, why string, want bool, pods []corev1.Pod) {
	key := client.ObjectKeyFromObject(m)
	bk := buildKey{key, ns.Name}
	defer func() {
		// A node that takes no new pods keeps its image for later.
		if why != "" && ns.Phase != v1alpha1.ModelBuilding {
			ns.Phase, ns.Message = v1alpha1.ModelUnavailable, why
		}
	}()
	if ns.Image != "" && c.imageGone(ctx, bk, ns.Image) {
		// The node agent deleted it, for example because it is stale after
		// an update of the driver; the node builds or fetches again.
		c.Log.Info("the image is gone from the node", "model", key.String(), "node", ns.Name, "image", ns.Image)
		ns.Image, ns.TemplateHash, ns.ImageSource = "", "", ""
		ns.Phase, ns.Message = v1alpha1.ModelPending, "the image is gone from the node"
	}
	if ns.Image != "" && ns.TemplateHash == hash {
		ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		c.Activator.BuildDone(key, ns.Name)
		// Pods of older templates on the node go.
		for i := range pods {
			p := &pods[i]
			if p.Spec.NodeName == ns.Name && p.Labels[LabelTemplateHash] != hash && !podGone(p) && (roleOf(p) != v1alpha1.RoleReplica || !podReady(p)) {
				_ = c.Client.Delete(ctx, p)
			}
		}
		return
	}
	if ns.Image != "" {
		// Replicas start from the older image until the new one is ready.
		ns.Phase = v1alpha1.ModelReady
	}
	c.mu.Lock()
	failed := c.failed[bk]
	running := c.builds[bk]
	c.mu.Unlock()
	if failed != nil && failed.generation == m.Generation && time.Now().Before(failed.retry) {
		return
	}
	// The image may be written although its record in the status was lost,
	// for example when the API server timed out: take it over.
	if running == "" && c.adoptImage(ctx, m, hash, ns) {
		return
	}
	var buildPod *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if roleOf(p) == v1alpha1.RoleBuild && p.Spec.NodeName == ns.Name && p.Labels[LabelTemplateHash] == hash && !podGone(p) {
			buildPod = p
		}
	}
	if buildPod == nil {
		if !want || why != "" {
			if ns.Image == "" && ns.Phase != v1alpha1.ModelFailed {
				ns.Phase, ns.Message = v1alpha1.ModelPending, ""
			}
			return
		}
		if c.fetchOrWait(ctx, m, hash, ns) {
			return
		}
		if ns.Image == "" {
			ns.Phase, ns.Message = v1alpha1.ModelBuilding, "waiting for GPUs for the build"
		} else {
			ns.Message = "waiting for GPUs to build the image of the new template"
		}
		c.Activator.Enqueue(c.ctx, ns.Name, key, taskBuild)
		return
	}
	if ns.Image == "" {
		ns.Phase = v1alpha1.ModelBuilding
	}
	ns.Message = "building the image in pod " + buildPod.Name
	if running == buildPod.Name {
		return
	}
	c.mu.Lock()
	c.builds[bk] = buildPod.Name
	c.mu.Unlock()
	go c.build(m.DeepCopy(), hash, ns.Name, buildPod.Name)
}

// build runs the warm-up and writes the image of the build pod on a node.
func (c *Controller) build(m *v1alpha1.Model, hash, node, pod string) {
	key := client.ObjectKeyFromObject(m)
	bk := buildKey{key, node}
	ctx, cancel := context.WithTimeout(c.ctx, 90*time.Minute)
	defer cancel()
	b := m.Spec.Build
	o := build.Options{
		Namespace: m.Namespace, Pod: pod, Port: int(port(m)),
		Output: int(max(b.OutputTokens, 1)), Requests: int(max(b.Requests, 1)), Concurrency: int(max(b.Concurrency, 1)),
		SkipWarmUp: b.Disabled,
	}
	for _, n := range b.InputTokens {
		o.Inputs = append(o.Inputs, int(n))
	}
	if len(o.Inputs) == 0 {
		o.Inputs = []int{128, 1024, 4096}
	}
	start := time.Now()
	res, err := c.Builder.Build(ctx, o)
	defer func() {
		c.mu.Lock()
		delete(c.builds, bk)
		c.mu.Unlock()
		c.Poke(key)
	}()
	if err != nil {
		c.Log.Warn("build failed", "model", key.String(), "node", node, "pod", pod, "error", err)
		c.mu.Lock()
		f := c.failed[bk]
		if f == nil || f.generation != m.Generation {
			f = &buildFailure{generation: m.Generation}
			c.failed[bk] = f
		}
		f.count++
		f.retry = time.Now().Add(min(buildBackoff<<min(f.count-1, 5), 30*time.Minute))
		c.mu.Unlock()
	} else {
		c.Log.Info("image built", "model", key.String(), "node", node, "image", res.Image, "warmUpSeconds", int(res.WarmUp.Seconds()), "parkSeconds", res.ParkSeconds)
		// The time of a build this gateway saw only the end of says nothing.
		if !res.Resumed {
			c.Router.WithStats(key, func(s *demand.Stats) { s.Built(node, time.Since(start).Seconds()) })
		}
	}
	if perr := retry.OnError(apiBackoff, func(err error) bool { return transient(err) || apierrors.IsConflict(err) }, func() error {
		cur := &v1alpha1.Model{}
		if err := c.Client.Get(c.ctx, key, cur); err != nil {
			return err
		}
		orig := cur.DeepCopy()
		ns := nodeStatus(cur, node)
		if ns == nil {
			cur.Status.Nodes = append(cur.Status.Nodes, v1alpha1.ModelNode{Name: node})
			ns = &cur.Status.Nodes[len(cur.Status.Nodes)-1]
		}
		if err != nil {
			if ns.Image == "" {
				ns.Phase = v1alpha1.ModelFailed
			}
			ns.Message = "build failed: " + err.Error()
		} else {
			ns.Image, ns.TemplateHash, ns.ImageSource = pod, hash, v1alpha1.ImageFromBuild
			ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		}
		return c.Client.Status().Patch(c.ctx, cur, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
	}); perr != nil && !apierrors.IsNotFound(perr) {
		c.Log.Warn("writing the build result failed", "model", key.String(), "node", node, "error", perr)
	}
	// The image stays; the build pod holds no GPU any more but goes.
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: m.Namespace, Name: pod}}
	_ = c.Client.Delete(c.ctx, p)
}

// adoptImage records a kept image of the current template on the node as
// the node's image, and reports whether it did.
func (c *Controller) adoptImage(ctx context.Context, m *v1alpha1.Model, hash string, ns *v1alpha1.ModelNode) bool {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: ns.Name}, n); err != nil {
		return false
	}
	name := buildPodName(m, hash, ns.Name)
	for _, img := range n.Status.Images {
		if img.Namespace != m.Namespace || img.Pod != name || !img.Kept {
			continue
		}
		// A build pod of that name still running is not done yet.
		p := &corev1.Pod{}
		if err := c.Client.Get(ctx, types.NamespacedName{Namespace: m.Namespace, Name: name}, p); err == nil && !podGone(p) {
			return false
		}
		c.Log.Info("taking over the image of the current template", "model", m.Namespace+"/"+m.Name, "node", ns.Name, "image", name, "fetched", img.Registry != nil && img.Registry.Fetched)
		ns.Image, ns.TemplateHash, ns.ImageSource = name, hash, v1alpha1.ImageFromBuild
		if img.Registry != nil && img.Registry.Fetched {
			ns.ImageSource = v1alpha1.ImageFromRegistry
			c.fetched(ctx, m, ns.Name, img)
		}
		ns.Phase, ns.Message = v1alpha1.ModelReady, ""
		c.mu.Lock()
		delete(c.failed, buildKey{client.ObjectKeyFromObject(m), ns.Name})
		c.mu.Unlock()
		return true
	}
	return false
}

// imageGone reports whether the image of a build has been missing from the
// GPUNode of its node for longer than imageGoneGrace.
func (c *Controller) imageGone(ctx context.Context, bk buildKey, image string) bool {
	n := &v1alpha1.GPUNode{}
	if err := c.Client.Get(ctx, types.NamespacedName{Name: bk.node}, n); err != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, img := range n.Status.Images {
		if img.Namespace == bk.model.Namespace && img.Pod == image {
			delete(c.missing, bk)
			return false
		}
	}
	if c.missing == nil {
		c.missing = map[buildKey]missingImage{}
	}
	now := time.Now()
	if mi, ok := c.missing[bk]; !ok || mi.image != image {
		c.missing[bk] = missingImage{image: image, since: now}
	}
	if now.Sub(c.missing[bk].since) < imageGoneGrace {
		return false
	}
	delete(c.missing, bk)
	return true
}
