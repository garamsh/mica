//go:build envtest_real

package tests_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// TestChart_RegistryMirrorsReachEveryHandlersMicad holds that node.registryMirrors is
// registry.mirrors of each handler's micad, beside the registry keys the handler sets itself,
// and that without it no handler has a registry section.
func TestChart_RegistryMirrorsReachEveryHandlersMicad(t *testing.T) {
	configs := func(args ...string) map[string]string {
		data, _, err := unstructured.NestedStringMap(find(t, render(t, args...), "ConfigMap", "micad-config").Object, "data")
		require.NoError(t, err)
		require.Len(t, data, 2)
		return data
	}
	for name, doc := range configs() {
		assert.NotContains(t, doc, `"registry"`, name)
	}
	for name, doc := range configs("--set-json", `node.registryMirrors={"registry.example.test":["http://mirror.example.test:5000"]}`,
		"--set", "node.handlers.mica-light.config.registry.ca_file=/etc/mica/ca.pem") {
		assert.Contains(t, doc, `"http://mirror.example.test:5000"`, name)
		assert.Contains(t, doc, `"registry.example.test": [`, name)
		if name == "mica-light.json.tmpl" {
			assert.Contains(t, doc, `"ca_file": "/etc/mica/ca.pem"`)
		}
	}
}

// TestChart_TheContainerdContentStoreReachesEveryHandlersMicad holds that
// node.containerdContentDir is registry.layer_directory of each handler's micad, mounted
// read-only into its container.
func TestChart_TheContainerdContentStoreReachesEveryHandlersMicad(t *testing.T) {
	const dir = "/var/lib/containerd/io.containerd.content.v1.content"
	objects := render(t, "--set", "node.containerdContentDir="+dir, "--set", "node.containerdContentRegistries={registry.example.test}")
	data, _, err := unstructured.NestedStringMap(find(t, objects, "ConfigMap", "micad-config").Object, "data")
	require.NoError(t, err)
	for name, doc := range data {
		assert.Contains(t, doc, `"layer_directory": "`+dir+`"`, name)
		assert.Contains(t, doc, `"layer_directory_registries": [`, name)
		assert.Contains(t, doc, `"registry.example.test"`, name)
	}

	var node appsv1.DaemonSet
	require.NoError(t, runtime.DefaultUnstructuredConverter.FromUnstructured(find(t, objects, "DaemonSet", "mica-node").Object, &node))
	mounted := 0
	for _, c := range node.Spec.Template.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.MountPath == dir {
				assert.True(t, m.ReadOnly, c.Name)
				mounted++
			}
		}
	}
	assert.Equal(t, len(data), mounted, "one mount for each handler's micad, and none for the node agent")
}
