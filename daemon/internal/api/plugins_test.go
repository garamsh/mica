package api_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// pluginKeeper is a machine.Service that records the plugins it was asked to apply.
type pluginKeeper struct {
	machine.Service
	applied []machine.Plugin
}

func (k *pluginKeeper) ApplyPlugins(_ context.Context, _ machine.MachineID, plugins []machine.Plugin) ([]machine.PluginServiceExec, error) {
	k.applied = plugins
	return nil, nil
}

func TestApplyPlugins_ReadsWhenEachServiceIsStartedAgain(t *testing.T) {
	m := &pluginKeeper{}
	_, err := serverOf(m).ApplyPlugins(context.Background(), &v1alpha2.ApplyPluginsRequest{MachineId: "m", Plugins: []*v1alpha2.Plugin{{Name: "p", Services: []*v1alpha2.PluginService{
		{Name: "unsaid"},
		{Name: "no", Restart: v1alpha2.RestartPolicy_RESTART_POLICY_NO},
		{Name: "failed", Restart: v1alpha2.RestartPolicy_RESTART_POLICY_ON_FAILURE},
		{Name: "driver", Restart: v1alpha2.RestartPolicy_RESTART_POLICY_ALWAYS},
	}}}})
	require.NoError(t, err)
	require.Len(t, m.applied, 1)
	assert.Equal(t, []machine.PluginService{
		{Name: "unsaid"}, {Name: "no"}, {Name: "failed", Restart: machine.RestartOnFailure}, {Name: "driver", Restart: machine.RestartAlways},
	}, m.applied[0].Services)
}
