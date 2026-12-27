package plugin_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	libplugin "github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/mica/internal/plugin"
)

func TestRestart(t *testing.T) {
	of := func(restart string) (map[string]libplugin.RestartPolicy, error) {
		m, err := plugin.ParseMetadata([]byte(`{"id": "screen", "version": "1", "customizations": {"mica": {"restart": ` + restart + `}}}`))
		require.NoError(t, err)
		return plugin.Restart(m, []string{"/usr/bin/Xvfb :1", "/usr/bin/other"})
	}

	got, err := of(`{"Xvfb": "always", "other": "on-failure"}`)
	require.NoError(t, err)
	assert.Equal(t, map[string]libplugin.RestartPolicy{"Xvfb": libplugin.RestartAlways, "other": libplugin.RestartOnFailure}, got)

	got, err = of("null")
	require.NoError(t, err)
	assert.Empty(t, got)

	for want, restart := range map[string]string{
		`the service "Xorg", which no --service`:    `{"Xorg": "always"}`,
		`the policy "unless-stopped", which is not`: `{"Xvfb": "unless-stopped"}`,
		`the policy "", which is not`:               `{"Xvfb": ""}`,
	} {
		_, err := of(restart)
		assert.ErrorContains(t, err, want)
	}
}
