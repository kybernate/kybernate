package gateway

import (
	"context"
	"fmt"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/kybernate/kybernate/api/v1alpha1"
)

// ModelPolicyName is the NetworkPolicy the gateway keeps in every namespace
// with Models.
const ModelPolicyName = "kybernate-models"

// ModelPolicy makes the pods of models reachable only through the gateway,
// so that clients cannot skip its API keys by calling a pod directly.
// The kubelet's probes come from the node and are not affected by
// NetworkPolicies in common CNIs.
type ModelPolicy struct {
	// Namespace and Labels select the pods of the gateway.
	Namespace string
	Labels    map[string]string
	// From are further peers that may reach the pods of models, for example
	// Prometheus.
	From []networkingv1.NetworkPolicyPeer
}

func (p *ModelPolicy) spec() networkingv1.NetworkPolicySpec {
	from := append([]networkingv1.NetworkPolicyPeer{{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": p.Namespace}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: p.Labels},
	}}, p.From...)
	return networkingv1.NetworkPolicySpec{
		PodSelector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key: LabelModel, Operator: metav1.LabelSelectorOpExists,
		}}},
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress:     []networkingv1.NetworkPolicyIngressRule{{From: from}},
	}
}

// ensurePolicy creates or updates the NetworkPolicy of the namespace.
func (c *Controller) ensurePolicy(ctx context.Context, namespace string) error {
	if c.ModelPolicy == nil {
		return nil
	}
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: ModelPolicyName, Namespace: namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, c.Client, np, func() error {
		if np.Labels == nil {
			np.Labels = map[string]string{}
		}
		np.Labels["app.kubernetes.io/managed-by"] = "kybernate-gateway"
		np.Spec = c.ModelPolicy.spec()
		return nil
	})
	if err != nil {
		return fmt.Errorf("the NetworkPolicy of the models in %s: %w", namespace, err)
	}
	return nil
}

// dropPolicy deletes the NetworkPolicy of a namespace without Models.
func (c *Controller) dropPolicy(ctx context.Context, namespace string) error {
	if c.ModelPolicy == nil {
		return nil
	}
	models := &v1alpha1.ModelList{}
	if err := c.Client.List(ctx, models, client.InNamespace(namespace)); err != nil {
		return err
	}
	for i := range models.Items {
		if models.Items[i].DeletionTimestamp == nil {
			return nil
		}
	}
	np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: ModelPolicyName, Namespace: namespace}}
	if err := c.Client.Delete(ctx, np); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}
