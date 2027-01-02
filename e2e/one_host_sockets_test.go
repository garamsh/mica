//go:build e2e_real

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
)

// A computer of one host passes the Computer contract's suite in a real guest, each caller of the suite
// with a client socket of its own (ADR 0265 item 10). Every scenario has a computer to itself.
func TestE2E_AClientSocketOfOneHostPassesTheComputerContract(t *testing.T) {
	n := startNode(t)
	h := startOneHost(t, n)
	image := n.registry.publish("shell", []string{"/bin/sh"}, hostPrograms(t, "sh", "echo", "cat", "seq", "sleep"))
	sandbox := map[string]any{
		"apiVersion": "agents.x-k8s.io/v1beta1", "kind": "Sandbox",
		"spec": map[string]any{"podTemplate": map[string]any{"spec": map[string]any{
			"runtimeClassName": oneHostRuntime,
			"containers": []any{map[string]any{
				"name": "computer", "image": image.Repository + "@" + image.Digest, "args": []any{"-c", "exec sleep infinity"},
				"resources": map[string]any{"limits": map[string]any{"cpu": "1", "memory": "256Mi"}},
			}},
		}}},
	}
	like := computertest.Config{Agent: computertest.Credential{Socket: "one"}}
	has := []string{
		computerapi.CapabilityExec, computerapi.CapabilityTerminal, computerapi.CapabilityFiles, computerapi.CapabilityPorts, computerapi.CapabilitySleep,
		computerapi.CapabilitySession, computerapi.CapabilityProcess,
	}
	scenarios := slices.Concat(computertest.Scenarios(computertest.PartBase), computertest.Scenarios(computertest.PartSession))
	for i, scenario := range slices.DeleteFunc(scenarios, func(s computertest.Scenario) bool { return !s.Applies(like, has) }) {
		t.Run(string(scenario.Part)+"/"+scenario.Name, func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("c%d", i)
			ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
			defer cancel()
			code, _ := h.call(t, ctx, http.MethodPut, name, sandbox)
			require.Equal(t, http.StatusCreated, code)
			t.Cleanup(func() { h.remove(t, name) })
			h.waitCondition(t, ctx, name, "Ready")
			cfg := h.suite(t, name)
			require.ElementsMatch(t, has, described(t, cfg), "a missing capability is absent from describe")
			scenario.Check(t, cfg)
		})
	}
}

// clientSocket is a client socket, as the administration socket takes and answers it.
type clientSocket struct {
	Name      string           `json:"name"`
	Computers []socketComputer `json:"computers"`
	Roles     []string         `json:"roles"`
	Path      string           `json:"path,omitempty"`
}

type socketComputer struct {
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

// described answers the capabilities that the computer says it has.
func described(t *testing.T, cfg computertest.Config) []string {
	t.Helper()
	at := cfg.Endpoint
	at.Socket = cfg.Agent.Socket
	transport := at.Transport()
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport, Timeout: time.Minute}).Get(at.Path(computerapi.PathDescribe))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var description struct {
		Capabilities []struct{ Name string } `json:"capabilities"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&description))
	var names []string
	for _, c := range description.Capabilities {
		names = append(names, c.Name)
	}
	return names
}

// remove deletes the Sandbox and waits until its computer is gone, so that the ones of the tests that
// failed do not take the host's memory from the others.
func (h *oneHost) remove(t *testing.T, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code, _ := h.call(t, ctx, http.MethodDelete, name, nil)
	require.Equal(t, http.StatusAccepted, code)
	for code != http.StatusNotFound {
		time.Sleep(200 * time.Millisecond)
		code, _ = h.call(t, ctx, http.MethodGet, name, nil)
	}
}

// waitCondition waits until the condition of the Sandbox is True.
func (h *oneHost) waitCondition(t *testing.T, ctx context.Context, name, wanted string) {
	t.Helper()
	for at := "no condition"; ; time.Sleep(200 * time.Millisecond) {
		require.NoError(t, ctx.Err(), "the Sandbox %s is not %s: %s", name, wanted, at)
		code, sandbox := h.call(t, ctx, http.MethodGet, name, nil)
		require.Equal(t, http.StatusOK, code)
		for _, condition := range sandbox.Status.Conditions {
			if condition.Type != wanted {
				continue
			}
			if condition.Status == "True" {
				return
			}
			at = condition.Message
		}
	}
}

// suite answers the suite's configuration for the computer named, whose callers have a socket each. The
// outsider's opens another computer.
func (h *oneHost) suite(t *testing.T, name string) computertest.Config {
	t.Helper()
	put := func(s clientSocket) computertest.Credential {
		var kept clientSocket
		code := h.ask(t, context.WithoutCancel(t.Context()), http.MethodPut, "sockets/"+s.Name, s, &kept)
		require.Less(t, code, http.StatusBadRequest)
		return computertest.Credential{Socket: kept.Path}
	}
	this := []socketComputer{{Namespace: oneHostNamespace, Name: name}}
	another := []socketComputer{{Namespace: oneHostNamespace, Name: "another"}}
	agent := clientSocket{Name: name + "-agent", Computers: this, Roles: []string{computerapi.RoleAgent}}
	other, person, outsider := agent, agent, agent
	other.Name, person.Name, outsider.Name = name+"-other", name+"-person", name+"-outsider"
	person.Roles = []string{computerapi.RoleAgent, computerapi.RolePerson}
	outsider.Computers = another
	return computertest.Config{
		Endpoint: wire.Endpoint{URL: "http://computer/v1/namespaces/" + oneHostNamespace + "/sandboxes/" + name},
		Agent:    put(agent), OtherAgent: put(other), Person: put(person), Outsider: put(outsider),
		Revoke: func(r computertest.Right) func() {
			whole := agent
			if r.Person {
				whole = person
			}
			less := whole
			if r.Action == computerapi.ActionDescribe {
				less.Computers = another
			} else {
				role := strings.ToLower(strings.TrimPrefix(r.Role.String(), "ROLE_"))
				less.Roles = slices.DeleteFunc(slices.Clone(whole.Roles), func(one string) bool { return one == role })
				require.Len(t, less.Roles, len(whole.Roles)-1, "%v is no right that a socket tells apart", r)
			}
			put(less)
			return func() { put(whole) }
		},
	}
}
