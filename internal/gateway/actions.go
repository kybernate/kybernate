package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// Annotations of a Model that ask the gateway for an action. Anyone who may
// patch the Model may set them, for example through the dashboard. The
// gateway carries the action out, removes the annotation and records the
// result in status.lastAction.
const (
	// AnnotationWake starts a replica if none runs or starts. Its value is
	// free, for example the time of the request.
	AnnotationWake = "kybernate.io/wake"
	// AnnotationEndReplica drains and ends the replica named in its value.
	AnnotationEndReplica = "kybernate.io/end-replica"
	// AnnotationEndIdle ends all replicas without requests in flight, down
	// to minReplicas, without waiting for idleAfter.
	AnnotationEndIdle = "kybernate.io/end-idle"
	// AnnotationBuildOn builds the image on the node named in its value.
	AnnotationBuildOn = "kybernate.io/build-on"
)

var actions = []struct {
	annotation string
	kind       v1alpha1.ActionKind
}{
	{AnnotationWake, v1alpha1.ActionWake},
	{AnnotationEndReplica, v1alpha1.ActionEndReplica},
	{AnnotationEndIdle, v1alpha1.ActionEndIdle},
	{AnnotationBuildOn, v1alpha1.ActionBuild},
}

// handleAction carries out the first action asked for in the annotations
// of the model, removes its annotation and records the result. It reports
// whether there was one.
func (c *Controller) handleAction(ctx context.Context, m *v1alpha1.Model, pods []corev1.Pod, nodes []placed) bool {
	key := client.ObjectKeyFromObject(m)
	for _, a := range actions {
		value, ok := m.Annotations[a.annotation]
		if !ok {
			continue
		}
		act := v1alpha1.ModelAction{Kind: a.kind, Value: value, Time: metav1.NewTime(time.Now())}
		act.Succeeded, act.Message = c.act(ctx, m, a.kind, strings.TrimSpace(value), pods, nodes)
		c.Log.Info("action", "model", key.String(), "kind", a.kind, "value", value, "succeeded", act.Succeeded, "message", act.Message)
		patch, _ := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{a.annotation: nil}}})
		if err := c.Client.Patch(ctx, m.DeepCopy(), client.RawPatch(types.MergePatchType, patch)); err != nil {
			c.Log.Warn("removing the annotation of an action failed", "model", key.String(), "annotation", a.annotation, "error", err)
			return true
		}
		if err := retry.OnError(apiBackoff, func(err error) bool { return transient(err) || apierrors.IsConflict(err) }, func() error {
			cur := &v1alpha1.Model{}
			if err := c.Client.Get(ctx, key, cur); err != nil {
				return err
			}
			orig := cur.DeepCopy()
			cur.Status.LastAction = &act
			return c.Client.Status().Patch(ctx, cur, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{}))
		}); err != nil && !apierrors.IsNotFound(err) {
			c.Log.Warn("recording an action failed", "model", key.String(), "error", err)
		}
		return true
	}
	return false
}

// act carries out one action and tells whether it did, and what happened.
func (c *Controller) act(ctx context.Context, m *v1alpha1.Model, kind v1alpha1.ActionKind, value string, pods []corev1.Pod, nodes []placed) (bool, string) {
	key := client.ObjectKeyFromObject(m)
	switch kind {
	case v1alpha1.ActionWake:
		if len(imageNodes(m)) == 0 {
			return false, "the model has no image on an available node yet"
		}
		for i := range pods {
			if p := &pods[i]; roleOf(p) == v1alpha1.RoleReplica && !podGone(p) {
				return true, "replica " + p.Name + " runs already"
			}
		}
		c.Activator.Force(c.ctx, key, true)
		return true, "starting a replica on the node that is ready fastest"

	case v1alpha1.ActionEndReplica:
		var pod *corev1.Pod
		for i := range pods {
			if pods[i].Name == value {
				pod = &pods[i]
			}
		}
		if pod == nil || roleOf(pod) != v1alpha1.RoleReplica || podGone(pod) {
			return false, fmt.Sprintf("%q is no running replica of the model", value)
		}
		if podReady(pod) && c.Router.ReadyReplicas(key) <= int(m.Spec.MinReplicas) {
			return false, fmt.Sprintf("minReplicas keeps %d replicas running", m.Spec.MinReplicas)
		}
		go func() {
			if err := c.Activator.end(c.ctx, key, pod.Name); err != nil {
				c.Log.Warn("ending a replica failed", "model", key.String(), "pod", pod.Name, "error", err)
			}
			c.Poke(key)
		}()
		return true, "draining and ending replica " + pod.Name

	case v1alpha1.ActionEndIdle:
		ended := c.endIdle(ctx, m, true)
		if len(ended) == 0 {
			return true, "no idle replica above minReplicas"
		}
		return true, "ended " + strings.Join(ended, ", ")

	case v1alpha1.ActionBuild:
		why := ""
		found := false
		for _, n := range nodes {
			if n.Name == value {
				found, why = true, n.Unavailable
			}
		}
		switch {
		case !found:
			return false, fmt.Sprintf("node %q is not in the placement of the model", value)
		case why != "":
			return false, "node " + value + ": " + why
		}
		if ns := nodeStatus(m, value); ns != nil && ns.Image != "" && ns.TemplateHash == templateHash(m) {
			return true, "node " + value + " has an image of the current template already"
		}
		c.Activator.WantBuild(key, value)
		return true, "building the image on node " + value
	}
	return false, "unknown action"
}
