package egressapi_test

import (
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// socketTable is a table as a gateway run on its own on a PC holds: no listen address, and two
// workspaces each known by its two sockets.
func socketTable() egressapi.Table {
	return egressapi.Table{
		Workspaces: []egressapi.Workspace{
			{ID: "aaaaaaaaaaaaaaaa", Socket: "/run/garam/a/proxy.sock", LLMSocket: "/run/garam/a/llm.sock", Hosts: []string{"api.example.com"}},
			{ID: "bbbbbbbbbbbbbbbb", Socket: "/run/garam/b/proxy.sock", LLMSocket: "/run/garam/b/llm.sock", Hosts: []string{"github.com"}},
		},
	}
}

func TestTable_CheckKnowsAWorkspaceByItsSocketsWithNoListenAddress(t *testing.T) {
	r, err := socketTable().Check()
	require.NoError(t, err)
	assert.False(t, r.Listen().IsValid(), "a table of sockets alone listens on no TCP address")
	assert.Equal(t, 2, r.Workspaces())

	for _, path := range []string{"/run/garam/a/proxy.sock", "/run/garam/a/llm.sock"} {
		a, ok := r.LookupSocket(path)
		require.True(t, ok, path)
		assert.Equal(t, "aaaaaaaaaaaaaaaa", a.ID, path)
		assert.Equal(t, "/run/garam/a/proxy.sock", a.Socket)
		assert.Equal(t, "/run/garam/a/llm.sock", a.LLMSocket)
		assert.True(t, a.Permits("api.example.com", 443))
		assert.False(t, a.Permits("github.com", 443), "a workspace reaches only its own hosts")
	}
	b, ok := r.LookupSocket("/run/garam/b/llm.sock")
	require.True(t, ok)
	assert.Equal(t, "bbbbbbbbbbbbbbbb", b.ID)
	_, ok = r.LookupSocket("/run/garam/c/proxy.sock")
	assert.False(t, ok)

	var ids []string
	for a := range r.All() {
		ids = append(ids, a.ID)
	}
	assert.ElementsMatch(t, []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"}, ids)
}

func TestTable_CheckTakesSourceAndSocketWorkspacesInOneTable(t *testing.T) {
	table := validTable()
	table.Workspaces = append(table.Workspaces, socketTable().Workspaces[0])
	r, err := table.Check()
	require.NoError(t, err)
	assert.Equal(t, 3, r.Workspaces())
	a, ok := r.Lookup(netip.MustParseAddr("10.88.0.2"))
	require.True(t, ok)
	assert.Equal(t, "0123456789abcdef", a.ID)
	s, ok := r.LookupSocket("/run/garam/a/proxy.sock")
	require.True(t, ok)
	assert.Equal(t, "aaaaaaaaaaaaaaaa", s.ID)
}

func TestTable_CheckRefusesAWorkspacesSocketsWhole(t *testing.T) {
	long := "/" + strings.Repeat("s", egressapi.MaxSocketPath) // MaxSocketPath+1 bytes
	tests := []struct {
		name   string
		change func(*egressapi.Table)
	}{
		{"a workspace that names a source and sockets", func(t *egressapi.Table) {
			t.Listen = netip.MustParseAddr("10.88.0.1")
			t.Workspaces[1].Source = netip.MustParseAddr("10.88.0.3")
		}},
		{"a workspace that names a source and an llm socket alone", func(t *egressapi.Table) {
			t.Listen = netip.MustParseAddr("10.88.0.1")
			t.Workspaces[1].Source, t.Workspaces[1].Socket = netip.MustParseAddr("10.88.0.3"), ""
		}},
		{"a workspace that names its proxy socket alone", func(t *egressapi.Table) { t.Workspaces[1].LLMSocket = "" }},
		{"a workspace that names its llm socket alone", func(t *egressapi.Table) { t.Workspaces[1].Socket = "" }},
		{"a source workspace in a table with no listen address", func(t *egressapi.Table) {
			t.Workspaces = append(t.Workspaces, egressapi.Workspace{ID: "cccccccccccccccc", Source: netip.MustParseAddr("10.88.0.3")})
		}},
		{"a relative socket", func(t *egressapi.Table) { t.Workspaces[1].Socket = "run/b/proxy.sock" }},
		{"a socket that is not clean", func(t *egressapi.Table) { t.Workspaces[1].Socket = "/run/garam/b/../b/proxy.sock" }},
		{"a socket with a trailing slash", func(t *egressapi.Table) { t.Workspaces[1].LLMSocket = "/run/garam/b/llm.sock/" }},
		{"a socket with a NUL", func(t *egressapi.Table) { t.Workspaces[1].Socket = "/run/garam/b/proxy\x00.sock" }},
		{"a socket longer than MaxSocketPath", func(t *egressapi.Table) { t.Workspaces[1].Socket = long }},
		{"one path for a workspace's two sockets", func(t *egressapi.Table) { t.Workspaces[1].LLMSocket = t.Workspaces[1].Socket }},
		{"another workspace's proxy socket", func(t *egressapi.Table) { t.Workspaces[1].Socket = t.Workspaces[0].Socket }},
		{"another workspace's llm socket as a proxy socket", func(t *egressapi.Table) { t.Workspaces[1].Socket = t.Workspaces[0].LLMSocket }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ok := socketTable()
			ok.Workspaces[1].Socket = "/" + strings.Repeat("s", egressapi.MaxSocketPath-1)
			_, err := ok.Check()
			require.NoError(t, err, "control: the table before the change checks, with a socket of MaxSocketPath bytes")
			table := socketTable()
			tt.change(&table)
			_, err = table.Check()
			assert.Error(t, err)
		})
	}
}
