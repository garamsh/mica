package shim_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/shim"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mvmd-light.json")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoadConfig(t *testing.T) {
	cfg, err := shim.LoadConfig(writeConfig(t, `{"runtimeHandler":"mvmd-light"}`))
	require.NoError(t, err)
	assert.Equal(t, shim.Config{RuntimeHandler: "mvmd-light", Socket: shimapi.DefaultSocket}, cfg)

	cfg, err = shim.LoadConfig(writeConfig(t, `{"runtimeHandler":"mvmd-computer","socket":"/run/other.sock"}`))
	require.NoError(t, err)
	assert.Equal(t, "/run/other.sock", cfg.Socket)
}

func TestLoadConfig_Refuses(t *testing.T) {
	tests := []struct{ name, body string }{
		{"no runtime handler", `{}`},
		{"an unknown field", `{"runtimeHandler":"mvmd-light","class":"light"}`},
		{"a relative socket", `{"runtimeHandler":"mvmd-light","socket":"shim.sock"}`},
		{"not JSON", `runtimeHandler: mvmd-light`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := shim.LoadConfig(writeConfig(t, tt.body))
			require.Error(t, err)
		})
	}
}
