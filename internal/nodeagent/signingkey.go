package nodeagent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client/config"
)

// signingKeyName is the entry of the Secret that holds the key.
const signingKeyName = "key"

// CreateSigningKey creates the Secret with the cluster's key for image
// signatures, given as namespace/name, unless it exists.
func CreateSigningKey(ctx context.Context, secret string) (created bool, err error) {
	cfg, err := config.GetConfig()
	if err != nil {
		return false, err
	}
	c, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return false, err
	}
	return createSigningKey(ctx, c, secret, time.Second)
}

// createSigningKey only ever creates: the account it runs with can neither
// read nor change Secrets, so an existing key is never replaced.
func createSigningKey(ctx context.Context, c kubernetes.Interface, secret string, retry time.Duration) (bool, error) {
	namespace, name, ok := strings.Cut(secret, "/")
	if !ok || namespace == "" || name == "" {
		return false, fmt.Errorf("invalid Secret %q, use namespace/name", secret)
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return false, err
	}
	s := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{"app.kubernetes.io/name": "kybernate"}},
		Type:       corev1.SecretTypeOpaque,
		Data:       map[string][]byte{signingKeyName: []byte(hex.EncodeToString(key))},
	}
	for {
		_, err := c.CoreV1().Secrets(namespace).Create(ctx, s, metav1.CreateOptions{})
		switch {
		case err == nil:
			return true, nil
		case apierrors.IsAlreadyExists(err):
			return false, nil
		}
		// The role of the account may have been created a moment ago.
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("creating the Secret %s: %w", secret, err)
		case <-time.After(retry):
		}
	}
}
