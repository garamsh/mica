//go:build envtest_real

package tests_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// internetValues is a release that serves internet egress: the installation's own ranges.
const internetValues = "node.egressForbidden={10.0.0.0/8}"

// TestChart_InternetEgressIsAnnouncedOnlyWhereItIsServed holds ADR 0231: internet-egress/v1 needs the
// installation's own ranges. The gateway's listener for a workspace's other TCP is there either way
// (ADR 0262), at a release of the gateway that has it, which a digest after the tag's version does
// not hide.
func TestChart_InternetEgressIsAnnouncedOnlyWhereItIsServed(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct {
		name      string
		set       string
		announced bool
	}{
		{"the installation's ranges", internetValues, true},
		{"the first gateway release with the listener", internetValues + ",gateway.image.tag=v0.1.0-dev.8", true},
		{"a later one", internetValues + ",gateway.image.tag=v0.1.0-dev.10", true},
		{"a version and a digest", internetValues + ",gateway.image.tag=v0.1.0-dev.8" + digest, true},
		{"no ranges of the installation's", "gateway.image.tag=v0.1.0-dev.8", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			objs := render(t, "--set", c.set)
			caps, _, err := unstructured.NestedString(find(t, objs, "RuntimeClass", "mica-light").Object, "metadata", "annotations", "sandbox.garam.sh/capabilities")
			require.NoError(t, err)
			data, _, err := unstructured.NestedStringMap(find(t, objs, "ConfigMap", "micad-config").Object, "data")
			require.NoError(t, err)
			require.NotEmpty(t, data)
			containers, _, err := unstructured.NestedSlice(find(t, objs, "DaemonSet", "sluice").Object, "spec", "template", "spec", "containers")
			require.NoError(t, err)

			if c.announced {
				assert.Contains(t, caps, "egress/v1,internet-egress/v1,")
			} else {
				assert.NotContains(t, caps, "internet-egress")
			}
			for name, doc := range data {
				assert.Contains(t, doc, `"tcp_port": 3181`, name)
			}
			assert.Contains(t, containers[0].(map[string]any)["args"], "--transparent-tcp-port=3181")
		})
	}
}

// TestChart_RefusesAGatewayThatDoesNotTakeAllOfAWorkspacesTCP holds ADR 0262: a workspace has no
// other way out, so a gateway release without the listener, one the chart reads no version from, and
// a listener turned off are refused, each with what to do.
func TestChart_RefusesAGatewayThatDoesNotTakeAllOfAWorkspacesTCP(t *testing.T) {
	digest := strings.Repeat("0123456789abcdef", 4)
	for name, c := range map[string]struct{ set, reason, todo string }{
		"a release before the listener": {"gateway.image.tag=v0.1.0-dev.7", `gateway.image.tag "v0.1.0-dev.7" is not read as v0.1.0-dev.8 or later`, "use such a tag"},
		"the same with a digest":        {"gateway.image.tag=v0.1.0-dev.7@sha256:" + digest, "is not read as v0.1.0-dev.8 or later", "use such a tag"},
		"a version of another build":    {"gateway.image.tag=v0.1.0-dev.9-amd64", "is not read as v0.1.0-dev.8 or later", "use such a tag"},
		"a tag that is no version":      {"gateway.image.tag=latest", `gateway.image.tag "latest" is not read as`, "use such a tag"},
		"a digest alone":                {"gateway.image.repository=registry.example.test/sluice@sha256,gateway.image.tag=" + digest, "is not read as", "use such a tag"},
		"the listener turned off":       {"gateway.transparent.tcpPort=0", `gateway.transparent.tcpPort must be a port number, not "0"`, "take it out of your values"},
		"the listener emptied":          {"gateway.transparent.tcpPort=null", "gateway.transparent.tcpPort must be a port number", "take it out of your values"},
	} {
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", c.set)
		require.Error(t, err, name)
		assert.Contains(t, out, c.reason, name)
		assert.Contains(t, out, c.todo, name)
	}
}

// The settings of micad that said how what a Machine opened left the node are refused where an
// operator's values name them, before micad would refuse them on each node. An empty list sets
// nothing.
func TestChart_RefusesAHandlersSettingsOfTheDirectWayOut(t *testing.T) {
	render(t, "--set", "node.handlers.mica-light.config.network.no_masquerade=null,node.handlers.mica-light.config.network.allow_prefixes=null")
	for _, field := range []string{"no_masquerade", "allow_prefixes"} {
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", "node.handlers.mica-light.config.network."+field+"={10.96.0.0/12}")
		require.Error(t, err, field)
		assert.Contains(t, out, "node.handlers.mica-light.config.network."+field+" is no setting any more")
		assert.Contains(t, out, "node.egressInternal")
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

// TestChart_RefusesValuesTheNodeWouldNotTake holds the values of internet egress to what the node
// agent, micad and the gateway take: a range of the installation's own that is not one, --set's {}
// among them, would announce internet-egress/v1 to a node that gives no workspace the internet.
func TestChart_RefusesValuesTheNodeWouldNotTake(t *testing.T) {
	render(t, "--set", internetValues+",node.egressForbidden={10.0.0.0/8,192.168.1.10/32,fd00::/8,::/0},node.egressInternal={git.example.test:443,db:65535}")
	const forbidden, internal, tcp = "node.egressForbidden holds", "node.egressInternal", "gateway.transparent.tcpPort"
	for set, reason := range map[string]string{
		"node.egressForbidden={}":                         forbidden,
		`node.egressForbidden={""}`:                       forbidden,
		"node.egressForbidden={not-a-range}":              forbidden,
		"node.egressForbidden={10.0.0.0}":                 forbidden,
		"node.egressForbidden={10.0.0.256/8}":             forbidden,
		"node.egressForbidden={10.0.0.0/33}":              forbidden,
		"node.egressForbidden={fd00:::/8}":                forbidden,
		"node.egressForbidden={::ffff:a00:0/104}":         forbidden,
		"node.egressForbidden={0:0:0:0:0:FFFF:a00:0/104}": forbidden,
		"node.egressInternal={}":                          internal,
		"node.egressInternal={git.example.test}":          internal,
		"node.egressInternal={git.example.test:0}":        internal,
		"node.egressInternal={git.example.test:65536}":    internal,
		"node.egressInternal={*.example.test:443}":        internal,
		"node.egressInternal={10.0.0.1:443}":              internal,
		"node.egressInternal={Git.example.test:443}":      internal,
		"node.egressInternal={a.test:443,a.test:443}":     "names a destination twice",
		"gateway.transparent.tcpPort=70000":               tcp,
		"gateway.transparent.tcpPort=-1":                  tcp,
		"gateway.transparent.tcpPort=3128":                "gateway.proxyPort is too",
		"gateway.transparent.tcpPort=3180":                "gateway.transparent.httpPort is too",
		"gateway.transparent.tcpPort=3181.5":              tcp,
	} {
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", internetValues+","+set)
		require.Error(t, err, set)
		assert.Contains(t, out, reason, set)
	}
	out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", internetValues, "--set-string", "gateway.transparent.tcpPort=3181")
	require.Error(t, err)
	assert.Contains(t, out, tcp)
}

// A values file can give either list as something else, which Helm ranges over as it can.
func TestChart_RefusesAListOfTheNodesThatIsNoList(t *testing.T) {
	for name, values := range map[string]string{
		"node.egressForbidden": "node:\n  egressForbidden:\n    a: 10.0.0.0/8\n",
		"node.egressInternal":  "node:\n  egressInternal: git.example.test:443\n",
	} {
		file := filepath.Join(t.TempDir(), "values.yaml")
		require.NoError(t, os.WriteFile(file, []byte(values), 0o600))
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "-f", file)
		require.Error(t, err, name)
		assert.Contains(t, out, name+" must be a list")
	}
}

// A number of a values file is written as the integer it is: Helm reads it as a float, whose own
// form for a large one the gateway does not take.
func TestChart_WritesTheGatewaysBoundsOfAValuesFileAsIntegers(t *testing.T) {
	values := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(values, []byte("gateway:\n  maxConnections: 1000000\n  maxLLMBodiesMiB: 2000000\n"), 0o600))
	containers, _, err := unstructured.NestedSlice(find(t, render(t, "--set", internetValues, "-f", values), "DaemonSet", "sluice").Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	args := containers[0].(map[string]any)["args"]
	assert.Contains(t, args, "--max-connections=1000000")
	assert.Contains(t, args, "--max-llm-bodies-mib=2000000")
}

// micad reads its configuration when it starts, so the DaemonSet's Pods are restarted when a value
// changes it, though nothing else of the DaemonSet does.
func TestChart_RestartsTheNodeAgentWhenMicadsConfigurationChanges(t *testing.T) {
	sum := func(set string) string {
		a, _, err := unstructured.NestedString(find(t, render(t, "--set", set), "DaemonSet", "mica-node").Object, "spec", "template", "metadata", "annotations", "checksum/micad-config")
		require.NoError(t, err)
		require.NotEmpty(t, a)
		return a
	}
	base := sum(internetValues)
	assert.Equal(t, base, sum(internetValues), "the same values")
	assert.NotEqual(t, base, sum(internetValues+",gateway.transparent.tcpPort=3190"), "another TCP port")
}
