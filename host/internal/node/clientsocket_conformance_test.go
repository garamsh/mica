package node_test

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/onehost/clientsocket"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1beta1 "github.com/garamsh/mica/lib/computerapi/computer/v1beta1"
	"github.com/garamsh/mica/lib/computerapi/computer/v1beta1/computertest"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/hostapi"
)

// TestAClientSocketPassesTheComputerContract runs the suite against the computers of one host, where each
// of its callers has a socket that opens the computer, and the outsider one that opens another.
func TestAClientSocketPassesTheComputerContract(t *testing.T) {
	like := computertest.Config{Agent: computertest.Credential{Socket: "one"}}
	t.Run("computer", func(t *testing.T) {
		t.Parallel()
		computertest.RunBase(t, socketSuite(t, false))
		node.CheckSessions(t, like, func(t *testing.T, scenario computertest.Scenario) computertest.Config {
			if scenario.Name == "SessionNotRenewed" {
				t.Skip("it waits minutes for what no socket decides, and is run with sessions elsewhere")
			}
			return socketSuite(t, false)
		})
	})
	t.Run("desk", func(t *testing.T) {
		t.Parallel()
		node.CheckSessions(t, like, func(t *testing.T, _ computertest.Scenario) computertest.Config { return socketSuite(t, true) }, node.DeskDevices...)
	})
}

func socketSuite(t *testing.T, desk bool) computertest.Config {
	t.Helper()
	// A socket's path is short.
	dir, err := os.MkdirTemp("", "host")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockets, err := clientsocket.Open(filepath.Join(dir, "objects"), filepath.Join(dir, "served"), slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	api, give := node.NewTestAPI(t, sockets, desk)
	require.NoError(t, sockets.Serve(api))
	t.Cleanup(sockets.Close)

	this := hostapi.Computer{Namespace: node.TestSandbox.Namespace, Name: node.TestSandbox.Name}
	another := hostapi.Computer{Namespace: this.Namespace, Name: "another"}
	put := func(socket hostapi.Socket) string {
		kept, _, err := sockets.Put(socket)
		require.NoError(t, err)
		return kept.Path
	}
	agent := hostapi.Socket{Name: "agent", Computers: []hostapi.Computer{this}, Roles: []string{computerapi.RoleAgent}}
	other, person, outsider := agent, agent, agent
	other.Name, person.Name, outsider.Name = "other", "person", "outsider"
	person.Roles = []string{computerapi.RoleAgent, computerapi.RolePerson}
	outsider.Computers = []hostapi.Computer{another}
	cfg := computertest.Config{
		Endpoint: wire.Endpoint{URL: "http://computer/v1/namespaces/" + this.Namespace + "/sandboxes/" + this.Name},
		Agent:    computertest.Credential{Socket: put(agent)}, OtherAgent: computertest.Credential{Socket: put(other)},
		Person: computertest.Credential{Socket: put(person)}, Outsider: computertest.Credential{Socket: put(outsider)},
		Revoke: func(r computertest.Right) func() {
			whole := agent
			if r.Person {
				whole = person
			}
			less := whole
			switch r.Action {
			case computerapi.ActionDescribe:
				less.Computers = outsider.Computers
			case computerapi.ActionRoleAssume:
				less.Roles = slices.DeleteFunc(slices.Clone(whole.Roles), func(role string) bool { return role == roleNames[r.Role] })
			default:
				assert.Fail(t, "a socket does not tell one action from another", "%s", r.Action)
			}
			put(less)
			return func() { put(whole) }
		},
	}
	give(&cfg)
	return cfg
}

var roleNames = map[computerv1beta1.Role]string{
	computerv1beta1.Role_ROLE_AGENT: computerapi.RoleAgent, computerv1beta1.Role_ROLE_PERSON: computerapi.RolePerson,
}
