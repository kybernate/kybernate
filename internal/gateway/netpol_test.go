package gateway

import (
	"context"
	"testing"

	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

func TestModelPolicyFollowsTheModelsOfANamespace(t *testing.T) {
	ctx := context.Background()
	a := testModel("a", 1)
	c := newClient(t, a)
	ctl := &Controller{Client: c, Log: quiet(), ModelPolicy: &ModelPolicy{
		Namespace: "kybernate-system",
		Labels:    map[string]string{"app.kubernetes.io/component": "gateway"},
		From:      []networkingv1.NetworkPolicyPeer{{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "monitoring"}}}},
	}}
	if err := ctl.ensurePolicy(ctx, "ml"); err != nil {
		t.Fatal(err)
	}
	np := &networkingv1.NetworkPolicy{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: ModelPolicyName}, np); err != nil {
		t.Fatal(err)
	}
	if sel := np.Spec.PodSelector.MatchExpressions; len(sel) != 1 || sel[0].Key != LabelModel {
		t.Fatalf("pod selector %+v", np.Spec.PodSelector)
	}
	if from := np.Spec.Ingress[0].From; len(from) != 2 || from[0].PodSelector.MatchLabels["app.kubernetes.io/component"] != "gateway" ||
		from[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "kybernate-system" {
		t.Fatalf("ingress %+v", np.Spec.Ingress)
	}

	// The policy stays while a Model is left in the namespace.
	if err := ctl.dropPolicy(ctx, "ml"); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: ModelPolicyName}, np); err != nil {
		t.Fatal("dropped while a Model is left:", err)
	}
	if err := c.Delete(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := ctl.dropPolicy(ctx, "ml"); err != nil {
		t.Fatal(err)
	}
	if err := c.Get(ctx, types.NamespacedName{Namespace: "ml", Name: ModelPolicyName}, np); !apierrors.IsNotFound(err) {
		t.Fatal("the policy outlived the last Model:", err)
	}
}

func TestNoModelPolicyWithoutTheOption(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ctl := &Controller{Client: c, Log: quiet()}
	if err := ctl.ensurePolicy(ctx, "ml"); err != nil {
		t.Fatal(err)
	}
	list := &networkingv1.NetworkPolicyList{}
	if err := c.List(ctx, list); err != nil || len(list.Items) != 0 {
		t.Fatalf("%v %v", list.Items, err)
	}
}
