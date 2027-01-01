//go:build kubernetes_real

package kubernetes_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An install that names nothing of the gateway's has one that made a key of its own, and that a
// workspace of either class reaches at an address no interface of the node had, with the model API
// its EgressPolicy names (ADR 0260). The control is a workspace without the policy, which the same
// gateway answers and binds nothing for.
func TestGateway_ServesAWorkspaceWithNothingPrepared(t *testing.T) {
	const namespace = "mica-gateway"
	must(t, "kubectl", "-n", namespace, "rollout", "status", "daemonset/sluice", "--timeout=200s")
	assert.Empty(t, must(t, "kubectl", "-n", namespace, "get", "secrets", "-o", "name"), "the setup: nobody made a Secret")
	var held struct {
		Keys []struct{ ID string }
	}
	require.NoError(t, json.Unmarshal([]byte(must(t, "curl", "-fsS", "--unix-socket", "/run/sluice/control.sock", "http://gateway/v1/keys")), &held))
	assert.Len(t, held.Keys, 1, "the key it made")

	registerModel(t, "model.example.test")
	apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "EgressPolicy", "metadata": object{"name": "a-model"}, "spec": object{"routes": []string{"a-model"}}})
	t.Cleanup(func() { must(t, "kubectl", "delete", "egresspolicy/a-model") })

	ask := fmt.Sprintf(`printf 'POST %s HTTP/1.1\r\nHost: gateway\r\n%s\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%%s' '%s' | nc -w 10 10.77.255.1 3129`, modelPath, modelKey, len(modelRequest), modelRequest)
	for _, c := range []struct{ name, class, policy, answer string }{
		{"gateway-light", "mica-light", "a-model", modelAnswer},
		{"gateway-computer", "mica-computer", "a-model", modelAnswer},
		{"gateway-without", "mica-light", "", "the workspace binds no llm secret of that name"},
	} {
		spec := podSpec(busybox, 1000, "")
		spec["runtimeClassName"] = c.class
		describeOnFailure(t, c.name)
		apply(t, object{"apiVersion": "v1", "kind": "Pod", "metadata": object{"name": c.name, "annotations": object{"sandbox.garam.sh/egress-policy": c.policy}}, "spec": spec})
		ready(t, c.name)
		eventually(t, "the gateway answers "+c.name, func() error {
			out, err := run("", "kubectl", "exec", c.name, "--", "sh", "-c", ask)
			if err == nil && !strings.Contains(out, c.answer) {
				err = fmt.Errorf("the gateway answers %q", out)
			}
			return err
		})
		deletePod(t, c.name)
	}
}

// A request that names a model the provider does not allow. The gateway says so only once it has the
// secret's value, sealed to its own key, and asks no model API.
const (
	modelPath    = "/llm/a-model/v1/messages"
	modelKey     = "X-Api-Key: {sandbox-route:a-model}"
	modelRequest = `{"model":"another","max_tokens":1,"messages":[]}`
	modelAnswer  = "the request names no model the secret allows"
)

// registerModel registers the ModelProvider a-model, of the API at host, with a key until the test ends.
func registerModel(t *testing.T, host string) {
	t.Helper()
	giveModelKey(t, "a-key-of-this-test")
	apply(t, object{"apiVersion": "sandbox.garam.sh/v1alpha1", "kind": "ModelProvider", "metadata": object{"name": "a-model"}, "spec": object{
		"provider": "anthropic", "host": host, "keyHeader": "authorization", "allowedModels": []string{"allowed"},
		"secretRef": object{"name": "a-model", "key": "api-key"},
	}})
	t.Cleanup(func() {
		must(t, "kubectl", "delete", "modelprovider/a-model")
		must(t, "kubectl", "-n", "mica-gateway", "delete", "secret", "a-model", "--ignore-not-found")
	})
	must(t, "kubectl", "wait", "--for=condition=Ready=True", "modelprovider/a-model", "--timeout=120s")
}

// giveModelKey makes the Secret of the ModelProvider a-model, or changes it, to hold the key.
func giveModelKey(t *testing.T, key string) {
	t.Helper()
	apply(t, object{"apiVersion": "v1", "kind": "Secret", "metadata": object{"name": "a-model", "namespace": "mica-gateway"}, "stringData": object{"api-key": key}})
}
