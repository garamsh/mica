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

// limitedRelease is a gateway release that knows --limited-name.
const limitedRelease = "gateway.image.tag=v0.1.0-dev.10"

// gatewayArgs is what the chart gives the gateway with the values args name.
func gatewayArgs(t *testing.T, args ...string) []any {
	t.Helper()
	containers, _, err := unstructured.NestedSlice(find(t, render(t, args...), "DaemonSet", "sluice").Object, "spec", "template", "spec", "containers")
	require.NoError(t, err)
	return containers[0].(map[string]any)["args"].([]any)
}

// valuesFile writes values to a file of its own and returns its path.
func valuesFile(t *testing.T, values string) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "values.yaml")
	require.NoError(t, os.WriteFile(file, []byte(values), 0o600))
	return file
}

// TestChart_EachLimitedNameIsAFlagOfTheGateway holds that the gateway is given one --limited-name
// for each name, from --set and from a values file alike, and none where the list is empty.
func TestChart_EachLimitedNameIsAFlagOfTheGateway(t *testing.T) {
	set := gatewayArgs(t, "--set", limitedRelease+",gateway.limitedNames[0].name=www.example.com,gateway.limitedNames[0].ports={80,443},gateway.limitedNames[1].name=db,gateway.limitedNames[1].ports={1,65535}")
	assert.Contains(t, set, "--limited-name=www.example.com=80,443")
	assert.Contains(t, set, "--limited-name=db=1,65535")

	file := valuesFile(t, "gateway:\n  limitedNames:\n    - {name: www.example.com, ports: [80, 65535]}\n")
	assert.Contains(t, gatewayArgs(t, "--set", limitedRelease, "-f", file), "--limited-name=www.example.com=80,65535")

	for _, empty := range []string{limitedRelease, limitedRelease + ",gateway.limitedNames=null"} {
		for _, a := range gatewayArgs(t, "--set", empty) {
			assert.NotContains(t, a, "--limited-name", empty)
		}
	}
}

// TestChart_LimitedNamesNeedAGatewayReleaseThatKnowsTheFlag holds that a list that is not empty
// is refused with a gateway whose tag is not read as v0.1.0-dev.10 or later, which would not start,
// and that an empty list asks nothing of the tag.
func TestChart_LimitedNamesNeedAGatewayReleaseThatKnowsTheFlag(t *testing.T) {
	const names = "gateway.limitedNames[0].name=www.example.com,gateway.limitedNames[0].ports={443}"
	digest := "@sha256:" + strings.Repeat("0123456789abcdef", 4)
	for _, tag := range []string{"v0.1.0-dev.10", "v0.1.0-dev.10" + digest, "v0.1.0-dev.11", "v0.1.0", "v0.2.0-dev.1"} {
		assert.Contains(t, gatewayArgs(t, "--set", names+",gateway.image.tag="+tag), "--limited-name=www.example.com=443", tag)
	}
	for _, set := range []string{
		"gateway.image.tag=v0.1.0-dev.9",
		"gateway.image.tag=v0.1.0-dev.9" + digest,
		"gateway.image.tag=latest",
		"gateway.image.tag=v0.1.0-dev.9-amd64",
		"gateway.image.repository=registry.example.test/sluice@sha256,gateway.image.tag=" + strings.Repeat("0123456789abcdef", 4),
	} {
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", names+","+set)
		require.Error(t, err, set)
		assert.Contains(t, out, "gateway.limitedNames needs gateway.image.tag", set)
		render(t, "--set", set)
	}
}

// longName is a name of 255 characters, each label within 63.
var longName = strings.Repeat(strings.Repeat("a", 63)+".", 3) + strings.Repeat("a", 63)

// TestChart_RefusesALimitedNameTheGatewayWouldNotTake holds that the render fails, saying what is
// wrong, for a value that is not a list of names, each given once, with ports.
func TestChart_RefusesALimitedNameTheGatewayWouldNotTake(t *testing.T) {
	render(t, "--set", limitedRelease, "-f", valuesFile(t, "gateway:\n  limitedNames:\n    - {name: a-1.example.test, ports: [1]}\n"))
	const notName, notPort, noPorts = "which is not a lowercase DNS name", "which is not a port from 1 to 65535", "must be a list of one port or more"
	for list, reason := range map[string]string{
		"www.example.com":                                             "gateway.limitedNames must be a list",
		"{a: 1}":                                                      "gateway.limitedNames must be a list",
		"[www.example.com]":                                           "which is not {name, ports}",
		"[{ports: [80]}]":                                             notName,
		"[{name: 5, ports: [80]}]":                                    notName,
		"[{name: WWW.example.com, ports: [80]}]":                      notName,
		"[{name: '*.example.com', ports: [80]}]":                      notName,
		"[{name: example.com., ports: [80]}]":                         notName,
		"[{name: 'example.com:80', ports: [80]}]":                     notName,
		"[{name: 192.0.2.1, ports: [80]}]":                            notName,
		"[{name: " + longName + ", ports: [80]}]":                     notName,
		"[{name: a.test}]":                                            noPorts,
		"[{name: a.test, ports: []}]":                                 noPorts,
		"[{name: a.test, ports: 80}]":                                 noPorts,
		"[{name: a.test, ports: [0]}]":                                notPort,
		"[{name: a.test, ports: [65536]}]":                            notPort,
		"[{name: a.test, ports: [-1]}]":                               notPort,
		"[{name: a.test, ports: [80.5]}]":                             notPort,
		"[{name: a.test, ports: ['80']}]":                             notPort,
		"[{name: a.test, ports: [80, https]}]":                        notPort,
		"[{name: a.test, ports: [80]}, {name: a.test, ports: [443]}]": "names a.test twice",
	} {
		file := valuesFile(t, "gateway:\n  limitedNames: "+list+"\n")
		out, err := helmTemplate(t, "--kube-version", kubeVersion, "--set", limitedRelease, "-f", file)
		require.Error(t, err, list)
		assert.Contains(t, out, reason, list)
	}
}
