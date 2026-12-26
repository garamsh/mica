//go:build envtest_real

package tests_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// internetValues is a release that serves internet egress: the gateway's address, the
// installation's own ranges and a gateway release with the TCP listener.
const internetValues = "gateway.listenAddress=10.77.255.1,node.egressForbidden={10.0.0.0/8},gateway.image.tag=v0.1.0-dev.8"

// TestChart_InternetEgressIsAnnouncedOnlyWhereItIsServed holds ADR 0231: internet-egress/v1 and the
// TCP redirect need egress control, the installation's own ranges and a gateway release that serves
// the TCP listener. A gateway release before it is given no flag it does not know.
func TestChart_InternetEgressIsAnnouncedOnlyWhereItIsServed(t *testing.T) {
	for _, c := range []struct {
		name      string
		set       string
		announced bool
		tcp       bool
	}{
		{"all three", internetValues, true, true},
		{"a later gateway release", internetValues + ",gateway.image.tag=v0.1.0-dev.10", true, true},
		{"no ranges of the installation's", "gateway.listenAddress=10.77.255.1,gateway.image.tag=v0.1.0-dev.8", false, true},
		{"no gateway address", "node.egressForbidden={10.0.0.0/8},gateway.image.tag=v0.1.0-dev.8", false, false},
		{"a gateway release before the listener", internetValues + ",gateway.image.tag=v0.1.0-dev.7", false, false},
		{"a gateway tag that is no version", internetValues + ",gateway.image.tag=latest", false, false},
		{"no TCP port", internetValues + ",gateway.transparent.tcpPort=0", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			objs := render(t, "--set", c.set)
			caps, _, err := unstructured.NestedString(find(t, objs, "RuntimeClass", "mica-light").Object, "metadata", "annotations", "sandbox.garam.sh/capabilities")
			require.NoError(t, err)
			data, _, err := unstructured.NestedStringMap(find(t, objs, "ConfigMap", "micad-config").Object, "data")
			require.NoError(t, err)
			containers, _, err := unstructured.NestedSlice(find(t, objs, "DaemonSet", "sluice").Object, "spec", "template", "spec", "containers")
			require.NoError(t, err)
			args := containers[0].(map[string]any)["args"]

			if c.announced {
				assert.Contains(t, caps, "egress/v1,internet-egress/v1,")
			} else {
				assert.NotContains(t, caps, "internet-egress")
			}
			for name, doc := range data {
				if c.tcp {
					assert.Contains(t, doc, `"tcp_port": 3181`, name)
				} else {
					assert.NotContains(t, doc, "tcp_port", name)
				}
			}
			if c.tcp {
				assert.Contains(t, args, "--transparent-tcp-port=3181")
			} else {
				assert.NotContains(t, args, "--transparent-tcp-port=3181")
			}
		})
	}
}

// TestChart_TheInternalDestinationsReachTheNodeAgent holds that node.egressInternal is what
// mica-node is given, and that nothing is given where it is empty.
func TestChart_TheInternalDestinationsReachTheNodeAgent(t *testing.T) {
	args := func(set string) []any {
		ds := find(t, render(t, "--set", set), "DaemonSet", "mica-node")
		containers, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		require.NoError(t, err)
		var all []any
		for _, c := range containers {
			a, _ := c.(map[string]any)["args"].([]any)
			all = append(all, a...)
		}
		return all
	}
	const flag = "--egress-internal=git.example.test:443,db.example.test:5432"
	assert.Contains(t, args(internetValues+",node.egressInternal={git.example.test:443,db.example.test:5432}"), flag)
	for _, a := range args(internetValues) {
		assert.NotContains(t, a, "--egress-internal")
	}
}

// TestChart_TheGatewaysBoundsAreSetOnlyWhenNamed holds that the gateway is given the connection
// bound and the idle timeout the values name, and neither flag when they are empty.
func TestChart_TheGatewaysBoundsAreSetOnlyWhenNamed(t *testing.T) {
	args := func(set string) []any {
		containers, _, err := unstructured.NestedSlice(find(t, render(t, "--set", set), "DaemonSet", "sluice").Object, "spec", "template", "spec", "containers")
		require.NoError(t, err)
		return containers[0].(map[string]any)["args"].([]any)
	}
	named := args(internetValues + ",gateway.maxConnections=256,gateway.idleTimeout=1h,gateway.maxLLMBodiesMiB=64")
	assert.Contains(t, named, "--max-connections=256")
	assert.Contains(t, named, "--idle-timeout=1h")
	assert.Contains(t, named, "--max-llm-bodies-mib=64")
	for _, a := range args(internetValues) {
		assert.NotContains(t, a, "--max-connections")
		assert.NotContains(t, a, "--idle-timeout")
		assert.NotContains(t, a, "--max-llm-bodies-mib")
	}
}
