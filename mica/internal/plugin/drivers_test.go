package plugin_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/mica/internal/plugin"
)

func TestDrivers(t *testing.T) {
	const pointer = `{"kind": "pointer/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 5001}`
	of := func(drivers string) (json.RawMessage, error) {
		m, err := plugin.ParseMetadata([]byte(`{"id": "input", "version": "1", "customizations": {"vscode": {"extensions": []}, "mica": {"drivers": ` + drivers + `}}}`))
		require.NoError(t, err)
		return plugin.Drivers(m, []string{"/usr/bin/other", "/usr/local/bin/pointerd --relative"})
	}

	got, err := of("[" + pointer + "]")
	require.NoError(t, err)
	assert.JSONEq(t, "["+pointer+"]", string(got))

	for name, drivers := range map[string]string{"none": "[]", "null": "null"} {
		got, err := of(drivers)
		require.NoError(t, err, name)
		assert.Nil(t, got, name)
	}
	m, err := plugin.ParseMetadata([]byte(nodeLike))
	require.NoError(t, err)
	got, err = plugin.Drivers(m, nil)
	require.NoError(t, err)
	assert.Nil(t, got, "a Feature with no customizations")

	for want, drivers := range map[string]string{
		"customizations.mica.drivers[0]: port 80":                                                       `[{"kind": "pointer/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 80}]`,
		"pointer/v2 for the version v2 of the Driver con":                                               `[{"kind": "pointer/v2", "contract": "v2"}]`,
		"pointer/v1alpha1 for the version v1alpha1 of the Driver contract, and this mica knows v1beta1": `[{"kind": "pointer/v1alpha1", "contract": "v1alpha1", "service": "pointerd", "port": 5001}]`,
		"pionter/v1beta1, which is no device":                                                           `[{"kind": "pionter/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 5001}]`,
		`unknown field "setings"`:                                                                       `[{"kind": "pointer/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 5001, "setings": {}}]`,
		`unknown field "slot"`:                                                                          `[{"kind": "monitor/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 5001, "sharedMemory": {"slots": 2, "slotBytes": 4096, "slot": 1}}]`,
		`contract "" is not a version`:                                                                  `[{"kind": "pointer/v1beta1", "CONTRACT": "v1beta1", "service": "pointerd", "port": 5001}]`,
		`pointer/v1beta1 and keyboard/v1beta1 are the one service "pointerd"`:                           "[" + pointer + `, {"kind": "keyboard/v1beta1", "contract": "v1beta1", "service": "pointerd", "port": 5002}]`,
		`the service "keyd", which no --service`:                                                        `[{"kind": "keyboard/v1beta1", "contract": "v1beta1", "service": "keyd", "port": 5001}]`,
	} {
		_, err := of(drivers)
		assert.ErrorContains(t, err, want)
	}
}
