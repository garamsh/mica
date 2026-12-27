//go:build envtest_real

package tests_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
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

// TestChart_InternetEgressReadsTheVersionOfAGatewayTagPinnedByDigest holds that a digest after
// the tag's version does not hide the version, and that where the tag keeps internet egress off
// the render and the install's notes say so while still succeeding.
func TestChart_InternetEgressReadsTheVersionOfAGatewayTagPinnedByDigest(t *testing.T) {
	const warning = "WARNING: node.egressForbidden is set, but gateway.image.tag"
	digest := "@sha256:" + strings.Repeat("0123456789abcdef", 4)
	kubeconfig := bareClusterKubeconfig(t)
	for _, c := range []struct {
		name   string
		set    string
		served bool
	}{
		{"a version", internetValues, true},
		{"a version and a digest", internetValues + ",gateway.image.tag=v0.1.0-dev.8" + digest, true},
		{"an old version and a digest", internetValues + ",gateway.image.tag=v0.1.0-dev.7" + digest, false},
		{"a digest alone", internetValues + ",gateway.image.repository=registry.example.test/sluice@sha256,gateway.image.tag=" + strings.Repeat("0123456789abcdef", 4), false},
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
			args := containers[0].(map[string]any)["args"]

			manifest, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", c.set)
			require.NoError(t, err, manifest)
			notes := installNotes(t, kubeconfig, c.set)

			if c.served {
				assert.Contains(t, caps, "internet-egress/v1")
				assert.Contains(t, args, "--transparent-tcp-port=3181")
				for name, doc := range data {
					assert.Contains(t, doc, `"tcp_port": 3181`, name)
				}
				assert.NotContains(t, manifest, warning)
				assert.NotContains(t, notes, warning)
			} else {
				assert.NotContains(t, caps, "internet-egress")
				assert.NotContains(t, args, "--transparent-tcp-port=3181")
				for name, doc := range data {
					assert.NotContains(t, doc, "tcp_port", name)
				}
				assert.Contains(t, manifest, "# "+warning)
				assert.Contains(t, notes, warning)
			}
		})
	}

	// The tag is not the reason where the ranges are not named.
	out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", "gateway.listenAddress=10.77.255.1,gateway.image.tag=latest")
	require.NoError(t, err, out)
	assert.NotContains(t, out, warning)
}

// installNotes is what helm install prints for the chart with set, from a client dry run, which
// installs nothing; helm 3 asks the cluster of kubeconfig for its version even so.
func installNotes(t *testing.T, kubeconfig, set string) string {
	t.Helper()
	out, err := exec.Command("helm", "install", "mica", chartDir, "--namespace", releaseNamespace, "--dry-run=client", "--kubeconfig", kubeconfig, "--set", set).CombinedOutput()
	require.NoError(t, err, "helm install --dry-run=client: %s", out)
	_, notes, found := strings.Cut(string(out), "\nNOTES:\n")
	require.True(t, found, "no NOTES in: %s", out)
	return notes
}

// bareClusterKubeconfig starts an API server holding nothing and returns a kubeconfig of it.
func bareClusterKubeconfig(t *testing.T) string {
	t.Helper()
	env := &envtest.Environment{}
	_, err := env.Start()
	require.NoError(t, err, "start envtest; KUBEBUILDER_ASSETS names its binaries")
	t.Cleanup(func() { assert.NoError(t, env.Stop()) })
	user, err := env.AddUser(envtest.User{Name: "helm", Groups: []string{"system:masters"}}, nil)
	require.NoError(t, err)
	kubeconfig, err := user.KubeConfig()
	require.NoError(t, err)
	file := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(file, kubeconfig, 0o600))
	return file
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
	out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", internetValues, "--set-string", "gateway.transparent.tcpPort=0")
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
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", "gateway.listenAddress=10.77.255.1", "-f", file)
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
	assert.NotEqual(t, base, sum(internetValues+",gateway.image.tag=v0.1.0-dev.7"), "a gateway release without the listener")
}
