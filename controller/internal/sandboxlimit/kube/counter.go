// Package kube counts the cluster's Sandboxes through the Kubernetes API.
package kube

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// pageSize is how many Sandboxes one list call asks for. The API server gives the number of the
// rest with the first page where it can, so a count usually costs one call.
const pageSize = 500

// Counter lists the Sandboxes' metadata, never their specs, straight from the API server.
type Counter struct {
	reader client.Reader
}

// NewCounter returns a Counter that lists through reader, which reads the API server and not a
// cache, so a count includes the Sandboxes created just before it.
func NewCounter(reader client.Reader) Counter {
	return Counter{reader: reader}
}

// CountSandboxes returns the number of Sandboxes in every namespace. It takes the first page's
// remaining item count where the API server gives one, and otherwise follows every page.
func (c Counter) CountSandboxes(ctx context.Context) (int, error) {
	count := 0
	continueToken := ""
	for {
		list := &metav1.PartialObjectMetadataList{}
		list.SetGroupVersionKind(sandboxv1beta1.GroupVersion.WithKind("SandboxList"))
		if err := c.reader.List(ctx, list, client.Limit(pageSize), client.Continue(continueToken)); err != nil {
			return 0, err
		}
		count += len(list.Items)
		if list.RemainingItemCount != nil {
			return count + int(*list.RemainingItemCount), nil
		}
		if list.Continue == "" {
			return count, nil
		}
		continueToken = list.Continue
	}
}
