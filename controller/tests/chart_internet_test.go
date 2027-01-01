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
	render(t, "--set", internetValues+",node.egressForbidden={10.0.0.0/8,192.168.1.10/32,fd00::/8,::/0},node.egressInternal={git.example.test:443,db:65535,10.0.0.1:443,[fd12::7]:7443,[2001:db8:0:1::]:7443,[1::2:3:4:5:6]:1,[1::2:0:0:3:4]:1,[1:0:0:2::3]:1}")
	const forbidden, internal, tcp = "node.egressForbidden holds", "node.egressInternal", "gateway.transparent.tcpPort"
	for set, reason := range map[string]string{
		"node.egressForbidden={}":                                             forbidden,
		`node.egressForbidden={""}`:                                           forbidden,
		"node.egressForbidden={not-a-range}":                                  forbidden,
		"node.egressForbidden={10.0.0.0}":                                     forbidden,
		"node.egressForbidden={10.0.0.256/8}":                                 forbidden,
		"node.egressForbidden={10.0.0.0/33}":                                  forbidden,
		"node.egressForbidden={fd00:::/8}":                                    forbidden,
		"node.egressForbidden={::ffff:a00:0/104}":                             forbidden,
		"node.egressForbidden={0:0:0:0:0:FFFF:a00:0/104}":                     forbidden,
		"node.egressInternal={}":                                              internal,
		"node.egressInternal={git.example.test}":                              internal,
		"node.egressInternal={git.example.test:0}":                            internal,
		"node.egressInternal={git.example.test:65536}":                        internal,
		"node.egressInternal={*.example.test:443}":                            internal,
		"node.egressInternal={10.0.0.1}":                                      internal,
		"node.egressInternal={10.0.0.1:0}":                                    internal,
		"node.egressInternal={10.0.0.256:443}":                                internal,
		"node.egressInternal={010.0.0.1:443}":                                 internal,
		"node.egressInternal={10.0.0.0/24:443}":                               internal,
		"node.egressInternal={*.10.0.0.1:443}":                                internal,
		"node.egressInternal={10.0.0.*:443}":                                  internal,
		"node.egressInternal={fd12::7}":                                       internal,
		"node.egressInternal={[fd12::7]}":                                     internal,
		"node.egressInternal={fd12::7:7443}":                                  internal,
		"node.egressInternal={[FD12::7]:7443}":                                internal,
		"node.egressInternal={[fd12:0::7]:7443}":                              internal,
		"node.egressInternal={[fd12::0:7]:7443}":                              internal,
		"node.egressInternal={[fd12:0:0:1:2:3:4:7]:1,[fd12:0:0:0:0:0:0:7]:1}": internal,
		"node.egressInternal={[::ffff:a00:1]:443}":                            internal,
		"node.egressInternal={[1::2:3:4:5:6:7]:443}":                          internal,
		"node.egressInternal={[1::2:0:0:0:3]:443}":                            internal,
		"node.egressInternal={[1:0:0:2::3:4]:443}":                            internal,
		"node.egressInternal={[fe80::1%eth0]:443}":                            internal,
		"node.egressInternal={Git.example.test:443}":                          internal,
		"node.egressInternal={a.test:443,a.test:443}":                         "names a destination twice",
		"gateway.transparent.tcpPort=70000":                                   tcp,
		"gateway.transparent.tcpPort=-1":                                      tcp,
		"gateway.transparent.tcpPort=3128":                                    "gateway.proxyPort is too",
		"gateway.transparent.tcpPort=3180":                                    "gateway.transparent.httpPort is too",
		"gateway.transparent.tcpPort=3181.5":                                  tcp,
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

// gateway.destinationCAs is the gateway's flag, and a directory of each ConfigMap, which the Pod
// starts without. No value of it leaves the DaemonSet as it is without one.
func TestChart_TheGatewayTrustsTheCAsOfTheDestinationsNamed(t *testing.T) {
	gateway := func(args ...string) (flags []string, mounts, volumes []any) {
		ds := find(t, render(t, args...), "DaemonSet", "sluice")
		containers, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "containers")
		require.NoError(t, err)
		all, _, err := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
		require.NoError(t, err)
		for _, a := range all {
			if strings.HasPrefix(a, "--destination-ca-file=") {
				flags = append(flags, a)
			}
		}
		ms, _, err := unstructured.NestedSlice(containers[0].(map[string]any), "volumeMounts")
		require.NoError(t, err)
		for _, m := range ms {
			if strings.HasPrefix(m.(map[string]any)["name"].(string), "destination-ca-") {
				mounts = append(mounts, m)
			}
		}
		vs, _, err := unstructured.NestedSlice(ds.Object, "spec", "template", "spec", "volumes")
		require.NoError(t, err)
		for _, v := range vs {
			if strings.HasPrefix(v.(map[string]any)["name"].(string), "destination-ca-") {
				volumes = append(volumes, v)
			}
		}
		return flags, mounts, volumes
	}
	volume := func(name, configMap, key string) map[string]any {
		return map[string]any{"name": name, "configMap": map[string]any{
			"name": configMap, "optional": true,
			"items": []any{map[string]any{"key": key, "path": "ca.crt"}},
		}}
	}
	mount := func(name, path string) map[string]any {
		return map[string]any{"name": name, "mountPath": path, "readOnly": true}
	}

	flags, mounts, volumes := gateway("--set", "gateway.image.tag=v0.1.0-dev.18", "--set-json",
		`gateway.destinationCAs=[{"hosts":["10.0.0.5:7443","[fd12::7]:7443"],"configMap":"node-api","key":"ca.crt"},{"hosts":["git.example.test:443"],"configMap":"git","key":"root.pem"}]`)
	assert.Equal(t, []string{
		"--destination-ca-file=10.0.0.5:7443,[fd12::7]:7443=/etc/sluice/destination-ca/0/ca.crt",
		"--destination-ca-file=git.example.test:443=/etc/sluice/destination-ca/1/ca.crt",
	}, flags)
	assert.Equal(t, []any{mount("destination-ca-0", "/etc/sluice/destination-ca/0"), mount("destination-ca-1", "/etc/sluice/destination-ca/1")}, mounts)
	assert.Equal(t, []any{volume("destination-ca-0", "node-api", "ca.crt"), volume("destination-ca-1", "git", "root.pem")}, volumes)

	// A name and a key that YAML would read as another type are still strings.
	_, _, volumes = gateway("--set", "gateway.image.tag=v0.1.0-dev.18", "--set-json",
		`gateway.destinationCAs=[{"hosts":["a.test:443"],"configMap":"123","key":"true"}]`)
	assert.Equal(t, []any{volume("destination-ca-0", "123", "true")}, volumes)

	flags, mounts, volumes = gateway()
	assert.Empty(t, flags)
	assert.Empty(t, mounts)
	assert.Empty(t, volumes)
}

func TestChart_RefusesDestinationCAsTheGatewayWouldNotStartWith(t *testing.T) {
	const served = "gateway.image.tag=v0.1.0-dev.18"
	ca := func(hosts string) string { return `{"hosts":[` + hosts + `],"configMap":"c","key":"ca.crt"}` }
	render(t, "--set", served, "--set-json", "gateway.destinationCAs=["+ca(`"10.0.0.5:7443"`)+"]")
	const destination = "gateway.destinationCAs[0].hosts holds"
	const incomplete = "gateway.destinationCAs[0] must name hosts"
	for value, reason := range map[string]string{
		"[" + ca(`"10.0.0.0/24:443"`) + "]":                       destination,
		"[" + ca(`"*.example.test:443"`) + "]":                    destination,
		"[" + ca(`"*.10.0.0.5:443"`) + "]":                        destination,
		"[" + ca(`"10.0.0.5"`) + "]":                              destination,
		"[" + ca(`"example.test"`) + "]":                          destination,
		"[" + ca(`"[fd12::7]"`) + "]":                             destination,
		"[" + ca("") + "]":                                        incomplete,
		`[{"configMap":"c","key":"ca.crt"}]`:                      incomplete,
		`[{"hosts":["a.test:443"],"key":"k"}]`:                    incomplete,
		`[{"hosts":["a.test:443"],"configMap":"c"}]`:              incomplete,
		`[{"hosts":"a.test:443","configMap":"c","key":"k"}]`:      incomplete,
		"[" + ca(`"a.test:443","a.test:443"`) + "]":               "names a destination twice",
		"[" + ca(`"a.test:443"`) + "," + ca(`"a.test:443"`) + "]": "names a destination twice",
		`{"hosts":["a.test:443"]}`:                                "gateway.destinationCAs must be a list",
	} {
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", served, "--set-json", "gateway.destinationCAs="+value)
		require.Error(t, err, value)
		assert.Contains(t, out, reason, value)
	}
	out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", "gateway.image.tag=v0.1.0-dev.17", "--set-json", "gateway.destinationCAs=["+ca(`"a.test:443"`)+"]")
	require.Error(t, err)
	assert.Contains(t, out, "gateway.destinationCAs needs gateway.image.tag to be read as v0.1.0-dev.18 or later")
}
