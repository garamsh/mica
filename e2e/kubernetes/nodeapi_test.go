//go:build kubernetes_real

package kubernetes_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/garamsh/sluice/tokenapi/tokenv1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const nodePlaceholder = "Authorization: Bearer {sandbox-route:node}"

// A container calls the node API of its own node with a connection's token, at the node's address and
// port that its policy and the installation name, and reaches no other port of the node that they
// name too (ADR 0263).
func TestContainerCallsItsNodesAPI(t *testing.T) {
	makeNamespaces(t)
	node := strings.TrimSpace(must(t, "kubectl", "get", "nodes", "-o", "jsonpath={.items[*].metadata.name}"))
	address := nodeAddress(t, node)
	api, kubelet := address+":7443", address+":10250"
	certificate := serveNodeAPI(t, address)
	t.Cleanup(func() {
		must(t, "kubectl", "delete", "rolebinding", "node-api")
		must(t, "kubectl", "-n", "mica-system", "delete", "secret", "node-api")
	})
	apply(t, object{"apiVersion": "v1", "kind": "ConfigMap", "metadata": object{"name": "node-api-ca", "namespace": "mica-gateway"}, "data": object{"ca.crt": certificate}})
	t.Cleanup(func() { must(t, "kubectl", "-n", "mica-gateway", "delete", "configmap", "node-api-ca") })
	serveNodeServices(t, api, kubelet)

	b := serveBroker(t)
	b.learnContainers()
	// The token is one the node API verifies, of the ServiceAccount that may call it.
	b.answer("node", &tokenv1.IssueTokenResponse{
		AccessToken: strings.TrimSpace(must(t, "kubectl", "create", "token", "default", "--audience=sandbox-node-api")),
		Hosts:       []string{api}, Header: &tokenv1.Header{Name: "Authorization", Scheme: "Bearer"},
	})
	// takeGateway's gateway reads its public roots from this file. The node API's own is not in it.
	root, _, _ := certificates(t)
	require.NoError(t, os.WriteFile(filepath.Join(gatewayShared, "roots.pem"), []byte(root), 0o644))
	takeGateway(t)("")

	apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "EgressPolicy", "metadata": object{"name": "node", "namespace": bodies},
		"spec": object{"hosts": []string{api, kubelet}, "connections": []object{{"name": "node", "hosts": []string{api}}}}})
	startBody(t, "body", bodySpec("node"))
	giveAsk(t, "body")

	// A node that runs no such Sandbox answers 404 only to a caller it knows and allows.
	pause := "https://" + api + "/v1/namespaces/default/sandboxes/nothing/pause"
	call := func(headers ...string) string {
		return askWith(t, "body", "one", append(append([]string{"-ca", doorPath + "/ca.pem", "-post", "{}"}, headers...), pause, doorPath+"/gateway.sock")...)
	}
	eventually(t, "the node API takes the connection's token", func() error {
		if got := call("-header", nodePlaceholder); !strings.HasPrefix(got, "404 ") {
			return fmt.Errorf("the answer is %q", got)
		}
		return nil
	})
	assert.True(t, strings.HasPrefix(call(), "401 "), "the control: without the placeholder no token is put in")

	got := askDoor(t, "body", "one", "http://"+kubelet+"/pods")
	assert.True(t, strings.HasPrefix(got, "403 "), "another port of the node: %q", got)
	assert.NotEqual(t, refused, got, "the policy names it, so it is refused as the node's own")
}

// serveNodeServices installs the chart again with the node API on, the installation's internal
// destinations the ones given, and the gateway trusting the node API's certificate for the first,
// until the test ends.
func serveNodeServices(t *testing.T, api, other string) {
	t.Helper()
	chart := os.Getenv("MICA_CHART")
	require.NotEmpty(t, chart, "MICA_CHART names the installed chart: run make test-kubernetes")
	rollout := func() {
		t.Helper()
		must(t, "kubectl", "-n", "mica-system", "rollout", "status", "daemonset/mica-node", "--timeout=240s")
		must(t, "kubectl", "-n", "mica-gateway", "rollout", "status", "daemonset/sluice", "--timeout=200s")
	}
	internal, err := json.Marshal([]string{api, other})
	require.NoError(t, err)
	cas, err := json.Marshal([]object{{"hosts": []string{api}, "configMap": "node-api-ca", "key": "ca.crt"}})
	require.NoError(t, err)
	t.Cleanup(func() {
		must(t, "helm", "rollback", "mica", "--namespace", "mica-system")
		rollout()
	})
	must(t, "helm", "upgrade", "mica", chart, "--namespace", "mica-system", "--reuse-values",
		"--set", "node.nodeAPI.tlsSecretName=node-api", "--set-json", "node.egressInternal="+string(internal), "--set-json", "gateway.destinationCAs="+string(cas))
	rollout()
}
