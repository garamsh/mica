// Package kube reads the cluster's TrustPolicy and a Pod's pull secrets through the Kubernetes
// API, straight from the API server.
package kube

import (
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// Reader reads through a client.Reader that reaches the API server and not a cache, so a
// TrustPolicy or a pull secret changed just before an admission counts in it.
type Reader struct {
	reader client.Reader
}

// NewReader returns a Reader through reader, whose scheme holds core/v1 and lib/workspaceapi.
func NewReader(reader client.Reader) Reader {
	return Reader{reader: reader}
}

// ReadTrustPolicy reads the TrustPolicy named default. A cluster without one, or without the
// TrustPolicy CRD, has none.
func (r Reader) ReadTrustPolicy(ctx context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	var p workspaceapi.TrustPolicy
	err := r.reader.Get(ctx, client.ObjectKey{Name: workspaceapi.TrustPolicyName}, &p)
	switch {
	case err == nil:
		return p.Spec, true, nil
	case apierrors.IsNotFound(err) || meta.IsNoMatchError(err):
		return workspaceapi.TrustPolicySpec{}, false, nil
	default:
		return workspaceapi.TrustPolicySpec{}, false, err
	}
}

// ReadPullSecrets reads the Secrets names in namespace, leaving out those that do not exist.
func (r Reader) ReadPullSecrets(ctx context.Context, namespace string, names []string) ([]*corev1.Secret, error) {
	var out []*corev1.Secret
	for _, name := range names {
		var s corev1.Secret
		err := r.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &s)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		out = append(out, &s)
	}
	return out, nil
}
