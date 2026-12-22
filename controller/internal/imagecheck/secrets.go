package imagecheck

import (
	"context"

	corev1 "k8s.io/api/core/v1"
)

// SecretReader reads the pull secrets a Pod names in its namespace, leaving out one that does not
// exist, as kubelet pulls without it.
type SecretReader interface {
	ReadPullSecrets(ctx context.Context, namespace string, names []string) ([]*corev1.Secret, error)
}
