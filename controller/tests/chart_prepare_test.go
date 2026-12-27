//go:build envtest_real

package tests_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// An image fetched outside the kubelet can be run by another Pod of the node,
// so prepare gets its socket and its right only where the operator turns it on.
func TestChart_PrepareImagesIsOffUnlessTurnedOn(t *testing.T) {
	for name, c := range map[string]struct {
		args []string
		on   bool
	}{
		"default": {nil, false},
		"on":      {[]string{"--set", "node.prepareImages=true"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			objs := render(t, c.args...)

			agent := fmt.Sprint(find(t, objs, "DaemonSet", "mica-node").Object)
			rules, found, err := unstructured.NestedSlice(find(t, objs, "ClusterRole", "sandbox-node-api").Object, "rules")

			require.NoError(t, err)
			require.True(t, found)
			assert.Equal(t, c.on, strings.Contains(agent, "--cri-socket="), "the flag")
			assert.Equal(t, c.on, strings.Contains(fmt.Sprint(rules), "sandboxes/prepare"), "the right")
		})
	}
}
