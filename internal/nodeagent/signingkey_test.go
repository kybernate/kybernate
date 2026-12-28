package nodeagent

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func TestTheSigningKeyIsCreatedOnce(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientset()
	key := func() string {
		s, err := c.CoreV1().Secrets("sys").Get(ctx, "signing", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return string(s.Data[signingKeyName])
	}
	if created, err := createSigningKey(ctx, c, "sys/signing", time.Millisecond); err != nil || !created {
		t.Fatalf("created %v, %v", created, err)
	}
	first := key()
	if len(first) != 64 {
		t.Fatalf("key of %d characters", len(first))
	}
	if created, err := createSigningKey(ctx, c, "sys/signing", time.Millisecond); err != nil || created {
		t.Fatalf("second time: created %v, %v", created, err)
	}
	if key() != first {
		t.Fatal("the key was replaced")
	}
	if created, err := createSigningKey(ctx, c, "other/signing", time.Millisecond); err != nil || !created {
		t.Fatal(created, err)
	}
	s, _ := c.CoreV1().Secrets("other").Get(ctx, "signing", metav1.GetOptions{})
	if string(s.Data[signingKeyName]) == first {
		t.Fatal("two keys are the same")
	}
	for _, bad := range []string{"", "signing", "/signing", "sys/"} {
		if _, err := createSigningKey(ctx, c, bad, time.Millisecond); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestTheSigningKeyWaitsForTheRole(t *testing.T) {
	c := fake.NewClientset()
	left := 2
	c.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
		if left--; left >= 0 {
			return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "signing", nil)
		}
		return false, nil, nil
	})
	if created, err := createSigningKey(context.Background(), c, "sys/signing", time.Millisecond); err != nil || !created {
		t.Fatalf("created %v, %v", created, err)
	}
	left = 1 << 30
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := createSigningKey(ctx, c, "sys/other", time.Millisecond); !apierrors.IsForbidden(err) {
		t.Fatalf("error %v", err)
	}
}
