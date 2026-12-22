package releasemark_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/garamsh/mica/controller/internal/releasemark"
)

func runtimeClass(name string, annotations map[string]string) *nodev1.RuntimeClass {
	rc := &nodev1.RuntimeClass{Handler: name}
	rc.Name, rc.Annotations = name, annotations
	return rc
}

func annotationOf(t *testing.T, c client.Client, name string) (string, bool) {
	t.Helper()
	rc := &nodev1.RuntimeClass{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: name}, rc))
	v, ok := rc.Annotations[releasemark.Annotation]
	return v, ok
}

// The controller's release goes on each of its RuntimeClasses, the others'
// annotations kept, and one not there is left out.
func TestMarkWritesTheReleaseOnEachRuntimeClass(t *testing.T) {
	scheme := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(scheme))
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		runtimeClass("mica-light", map[string]string{"operator": "kept"}),
		runtimeClass("mica-computer", map[string]string{releasemark.Annotation: "v0.2.0"}),
		runtimeClass("runc", nil),
	).Build()

	require.NoError(t, releasemark.Mark(context.Background(), c, []string{"mica-light", "mica-computer", "absent"}, "v0.3.0"))
	for _, name := range []string{"mica-light", "mica-computer"} {
		v, _ := annotationOf(t, c, name)
		assert.Equal(t, "v0.3.0", v, name)
	}
	rc := &nodev1.RuntimeClass{}
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Name: "mica-light"}, rc))
	assert.Equal(t, "kept", rc.Annotations["operator"])
	_, ok := annotationOf(t, c, "runc")
	assert.False(t, ok, "a RuntimeClass not the controller's is not written")

	require.NoError(t, releasemark.Mark(context.Background(), c, []string{"mica-light"}, ""))
	_, ok = annotationOf(t, c, "mica-light")
	assert.False(t, ok, "an unstamped controller takes an earlier controller's release off")
}
