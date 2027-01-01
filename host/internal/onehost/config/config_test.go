package config_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/onehost/config"
	"github.com/garamsh/mica/lib/workspaceapi"
)

func load(t *testing.T, content string) (*config.Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return config.Load(path)
}

func TestLoad_ReadsWhatTheFileSays(t *testing.T) {
	cfg, err := load(t, `{
		"socket": {"path": "/run/a.sock", "mode": "0660"}, "socket_dir": "/run/clients", "state_dir": "/srv/mica",
		"runtimes": {"mica-computer": "/run/micad.sock"}, "trust_policy": {"requireSignature": true}
	}`)
	require.NoError(t, err)
	assert.Equal(t, &config.Config{
		Socket: config.Socket{Path: "/run/a.sock", Mode: "0660"}, SocketDir: "/run/clients", StateDir: "/srv/mica",
		Runtimes:    map[string]string{"mica-computer": "/run/micad.sock"},
		TrustPolicy: workspaceapi.TrustPolicySpec{RequireSignature: true},
	}, cfg)
	assert.Equal(t, fs.FileMode(0o660), cfg.Socket.Permissions())
}

func TestLoad_NeedsOnlyTheMicads(t *testing.T) {
	cfg, err := load(t, `{"runtimes": {"mica-computer": "/run/micad.sock"}}`)
	require.NoError(t, err)
	assert.Equal(t, config.Socket{Path: "/run/mica-host/host.sock", Mode: "0600"}, cfg.Socket)
	assert.Equal(t, "/run/mica-host/clients", cfg.SocketDir)
	assert.Equal(t, "/var/lib/mica-host", cfg.StateDir)
}

func TestLoad_RefusesWhatHasNoMeaning(t *testing.T) {
	_, err := config.Load(filepath.Join(t.TempDir(), "none.json"))
	require.ErrorIs(t, err, fs.ErrNotExist)
	for name, tc := range map[string]struct{ content, want string }{
		"no JSON":             {`{`, "unexpected end"},
		"an unknown field":    {`{"runtimes": {"a": "/a"}, "sokcet": {}}`, `unknown field "sokcet"`},
		"a field twice":       {`{"runtimes": {"a": "/a"}, "state_dir": "/a", "state_dir": "/b"}`, `duplicate field "state_dir"`},
		"another case":        {`{"runtimes": {"a": "/a"}, "State_Dir": "/a"}`, `unknown field "State_Dir"`},
		"no micad":            {`{}`, "runtimes: no micad"},
		"a micad of no name":  {`{"runtimes": {"": "/a"}}`, "runtimes: a micad has no name"},
		"a relative micad":    {`{"runtimes": {"a": "run/a"}}`, `runtimes.a: "run/a" is not an absolute path`},
		"a relative state":    {`{"runtimes": {"a": "/a"}, "state_dir": "srv"}`, `state_dir: "srv" is not`},
		"relative clients":    {`{"runtimes": {"a": "/a"}, "socket_dir": "run"}`, `socket_dir: "run" is not`},
		"a relative socket":   {`{"runtimes": {"a": "/a"}, "socket": {"path": "a"}}`, `socket.path: "a" is not`},
		"a mode of no socket": {`{"runtimes": {"a": "/a"}, "socket": {"mode": "1777"}}`, `socket.mode: "1777"`},
		"a mode of nobody":    {`{"runtimes": {"a": "/a"}, "socket": {"mode": "0060"}}`, `socket.mode: "0060"`},
		"a mode in decimal":   {`{"runtimes": {"a": "/a"}, "socket": {"mode": "0680"}}`, `socket.mode: "0680"`},
		"a signer not read":   {`{"runtimes": {"a": "/a"}, "trust_policy": {"cosign": {"publicKeys": ["none"]}}}`, "trust_policy: cosign"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := load(t, tc.content)
			assert.ErrorContains(t, err, tc.want)
		})
	}
}
