// Package kube reads a SandboxSnapshot and a Sandbox's annotations through the Kubernetes API.
package kube

import (
	"context"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/garamsh/mvmd/controller/internal/snapshotref"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// Reader reads straight from the API server, so a SandboxSnapshot that just became ready is seen.
type Reader struct {
	reader client.Reader
}

var _ snapshotref.Reader = Reader{}

// NewReader returns a Reader through reader, which reads the API server and not a cache.
func NewReader(reader client.Reader) Reader {
	return Reader{reader: reader}
}

// SandboxSnapshot reads one SandboxSnapshot.
func (r Reader) SandboxSnapshot(ctx context.Context, namespace, name string) (*workspaceapi.SandboxSnapshot, error) {
	snap := &workspaceapi.SandboxSnapshot{}
	if err := r.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, snap); err != nil {
		return nil, translate(err)
	}
	return snap, nil
}

// SandboxAnnotations reads a Sandbox's metadata only, never its spec, and answers its
// annotations.
func (r Reader) SandboxAnnotations(ctx context.Context, namespace, name string) (map[string]string, error) {
	obj := &metav1.PartialObjectMetadata{}
	obj.SetGroupVersionKind(sandboxv1beta1.GroupVersion.WithKind("Sandbox"))
	if err := r.reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, obj); err != nil {
		return nil, translate(err)
	}
	if obj.Annotations == nil {
		return map[string]string{}, nil
	}
	return obj.Annotations, nil
}

func translate(err error) error {
	if apierrors.IsNotFound(err) {
		return snapshotref.ErrNotFound
	}
	return err
}
