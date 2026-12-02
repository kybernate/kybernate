package gateway

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// placed is a node of a model's placement.
type placed struct {
	Name string
	// Unavailable tells why the node takes no new pods of the model now, or
	// is empty.
	Unavailable string
	// Free is the number of pool GPUs the node reports without a lease.
	Free int
}

// placement returns the nodes a model may run on, sorted by name. Nodes
// named in the spec or selected by labels appear also while they cannot take
// pods, with the reason. Without names and selector, the model may run on
// every node whose Kybernate pool has enough GPUs.
func placement(ctx context.Context, c client.Client, m *v1alpha1.Model) ([]placed, error) {
	gpuNodes := &v1alpha1.GPUNodeList{}
	if err := c.List(ctx, gpuNodes); err != nil {
		return nil, err
	}
	byName := map[string]*v1alpha1.GPUNode{}
	for i := range gpuNodes.Items {
		byName[gpuNodes.Items[i].Name] = &gpuNodes.Items[i]
	}
	var names []string
	if m.Spec.NodeName != "" {
		names = append(names, m.Spec.NodeName)
	}
	names = append(names, m.Spec.Placement.NodeNames...)
	explicit := len(names) > 0 || len(m.Spec.Placement.NodeSelector) > 0
	if len(names) == 0 {
		for n := range byName {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	selector := labels.SelectorFromSet(m.Spec.Placement.NodeSelector)
	need := int(gpuCount(&m.Spec.Template))
	var out []placed
	for _, name := range names {
		node := &corev1.Node{}
		err := c.Get(ctx, types.NamespacedName{Name: name}, node)
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		found := err == nil
		if found && !selector.Matches(labels.Set(node.Labels)) {
			continue
		}
		gn := byName[name]
		pool, free := 0, 0
		if gn != nil {
			for _, g := range gn.Status.GPUs {
				if g.State == v1alpha1.GPUStateReserved {
					pool++
					if g.LeasedTo == nil {
						free++
					}
				}
			}
		}
		if !explicit && pool < need {
			continue
		}
		p := placed{Name: name, Free: free}
		switch {
		case !found:
			p.Unavailable = "the node does not exist"
		case gn == nil:
			p.Unavailable = "the node has no GPUNode; is the node agent running?"
		case node.Spec.Unschedulable:
			p.Unavailable = "the node is cordoned"
		case !nodeReady(node):
			p.Unavailable = "the node is not ready"
		case pool < need:
			p.Unavailable = fmt.Sprintf("the Kybernate pool of the node has %d GPUs, a replica needs %d", pool, need)
		default:
			if q, ok := node.Status.Allocatable[ResourceName]; !ok || q.Value() < int64(need) {
				p.Unavailable = fmt.Sprintf("the node offers no %s; are the leases of the node agent enabled?", ResourceName)
			} else if t := untolerated(node.Spec.Taints, m.Spec.Template.Spec.Tolerations); t != "" {
				p.Unavailable = "the template does not tolerate the taint " + t
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func nodeReady(n *corev1.Node) bool {
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// untolerated returns the first taint that keeps new pods off the node and
// that no toleration matches, as key=value:effect, or "".
func untolerated(taints []corev1.Taint, tols []corev1.Toleration) string {
	for _, t := range taints {
		if t.Effect != corev1.TaintEffectNoSchedule && t.Effect != corev1.TaintEffectNoExecute {
			continue
		}
		ok := false
		for _, tol := range tols {
			if tolerates(tol, t) {
				ok = true
				break
			}
		}
		if !ok {
			var b strings.Builder
			b.WriteString(t.Key)
			if t.Value != "" {
				b.WriteString("=" + t.Value)
			}
			b.WriteString(":" + string(t.Effect))
			return b.String()
		}
	}
	return ""
}

// tolerates matches a toleration against a taint like the kube-scheduler
// does for the operators Exists and Equal.
func tolerates(tol corev1.Toleration, t corev1.Taint) bool {
	if tol.Effect != "" && tol.Effect != t.Effect {
		return false
	}
	if tol.Key == "" {
		return tol.Operator == corev1.TolerationOpExists
	}
	if tol.Key != t.Key {
		return false
	}
	switch tol.Operator {
	case corev1.TolerationOpExists:
		return true
	case "", corev1.TolerationOpEqual:
		return tol.Value == t.Value
	}
	return false
}

// nodeStatus returns the entry of a node in the model's status, or nil.
func nodeStatus(m *v1alpha1.Model, node string) *v1alpha1.ModelNode {
	for i := range m.Status.Nodes {
		if m.Status.Nodes[i].Name == node {
			return &m.Status.Nodes[i]
		}
	}
	return nil
}

// readyOn reports whether the node has an image of the model's current
// template, and returns it.
func readyOn(m *v1alpha1.Model, node string) (string, bool) {
	ns := nodeStatus(m, node)
	if ns == nil || ns.Phase != v1alpha1.ModelReady || ns.Image == "" || ns.TemplateHash != m.Status.TemplateHash {
		return "", false
	}
	return ns.Image, true
}

// imageNodes are the nodes with a ready image of the model, sorted by name.
func imageNodes(m *v1alpha1.Model) []string {
	var out []string
	for _, ns := range m.Status.Nodes {
		if _, ok := readyOn(m, ns.Name); ok {
			out = append(out, ns.Name)
		}
	}
	slices.Sort(out)
	return out
}

// share is the part of a model-wide count that the node of the given rank
// among n nodes gets: the count spread evenly, the first nodes one more.
func share(total int32, rank, n int) int32 {
	if n <= 0 {
		return total
	}
	s := total / int32(n)
	if int32(rank) < total%int32(n) {
		s++
	}
	return s
}

// wantStandby is the number of standbys the model should have on a node:
// the plan, within the node's share of MinStandby and MaxStandby.
func wantStandby(m *v1alpha1.Model, node string) int32 {
	nodes := imageNodes(m)
	rank := slices.Index(nodes, node)
	if rank < 0 {
		return 0
	}
	lo := share(m.Spec.MinStandby, rank, len(nodes))
	hi := share(max(m.Spec.MaxStandby, m.Spec.MinStandby), rank, len(nodes))
	var plan int32
	if ns := nodeStatus(m, node); ns != nil {
		plan = ns.Plan.Standby
	}
	return min(max(plan, lo), hi)
}
