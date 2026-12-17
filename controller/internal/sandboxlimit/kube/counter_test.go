package kube_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/garamsh/mvmd/controller/internal/sandboxlimit/kube"
)

func TestCountSandboxes_CountsEveryNamespace(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, sandboxv1beta1.AddToScheme(scheme))
	var objects []client.Object
	for i, namespace := range []string{"team-a", "team-a", "team-b"} {
		objects = append(objects, &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("sandbox-%d", i)},
		})
	}
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()

	count, err := kube.NewCounter(reader).CountSandboxes(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 3, count)
}

// pagedReader answers a Sandbox metadata list in the pages it holds, keyed by continue token.
type pagedReader struct {
	client.Reader
	pages map[string]metav1.PartialObjectMetadataList
	asked []string
}

func (r *pagedReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := client.ListOptions{}
	options.ApplyOptions(opts)
	if options.Limit != 500 {
		return fmt.Errorf("asked for pages of %d", options.Limit)
	}
	metadata, ok := list.(*metav1.PartialObjectMetadataList)
	if !ok || metadata.GroupVersionKind() != sandboxv1beta1.GroupVersion.WithKind("SandboxList") {
		return errors.New("not a Sandbox metadata list")
	}
	r.asked = append(r.asked, options.Continue)
	page, ok := r.pages[options.Continue]
	if !ok {
		return fmt.Errorf("no page at %q", options.Continue)
	}
	page.DeepCopyInto(metadata)
	return nil
}

func items(n int) []metav1.PartialObjectMetadata {
	return make([]metav1.PartialObjectMetadata, n)
}

func TestCountSandboxes_TakesTheRemainingItemCount(t *testing.T) {
	remaining := int64(1234)
	reader := &pagedReader{pages: map[string]metav1.PartialObjectMetadataList{
		"": {ListMeta: metav1.ListMeta{Continue: "next", RemainingItemCount: &remaining}, Items: items(500)},
	}}

	count, err := kube.NewCounter(reader).CountSandboxes(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1734, count)
	assert.Equal(t, []string{""}, reader.asked)
}

func TestCountSandboxes_FollowsEveryPageWithoutARemainingCount(t *testing.T) {
	reader := &pagedReader{pages: map[string]metav1.PartialObjectMetadataList{
		"":   {ListMeta: metav1.ListMeta{Continue: "p2"}, Items: items(500)},
		"p2": {ListMeta: metav1.ListMeta{Continue: "p3"}, Items: items(500)},
		"p3": {Items: items(7)},
	}}

	count, err := kube.NewCounter(reader).CountSandboxes(context.Background())

	require.NoError(t, err)
	assert.Equal(t, 1007, count)
	assert.Equal(t, []string{"", "p2", "p3"}, reader.asked)
}

func TestCountSandboxes_ReturnsTheListError(t *testing.T) {
	reader := &pagedReader{pages: map[string]metav1.PartialObjectMetadataList{
		"": {ListMeta: metav1.ListMeta{Continue: "gone"}, Items: items(500)},
	}}

	_, err := kube.NewCounter(reader).CountSandboxes(context.Background())

	require.ErrorContains(t, err, `no page at "gone"`)
}
