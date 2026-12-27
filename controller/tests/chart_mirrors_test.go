//go:build envtest_real

package tests_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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
