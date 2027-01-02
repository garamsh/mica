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
	execs   []machine.PluginServiceExec
}

func (k *pluginKeeper) ApplyPlugins(_ context.Context, _ machine.MachineID, plugins []machine.Plugin) ([]machine.PluginServiceExec, error) {
	k.applied = plugins
	return k.execs, nil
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

func TestApplyPlugins_AnswersHowOftenEachServiceWasStartedAgainAndHowItEnded(t *testing.T) {
	m := &pluginKeeper{execs: []machine.PluginServiceExec{
		{Plugin: "p", Service: "steady", Exec: "service/p/steady/1"},
		{Plugin: "p", Service: "screen", Exec: "service/p/screen/5", Restarts: 3, LastEnd: &machine.ExecRecord{ID: "service/p/screen/4", Status: machine.ExecExited, TermSignal: 9}},
	}}
	resp, err := serverOf(m).ApplyPlugins(context.Background(), &v1alpha2.ApplyPluginsRequest{MachineId: "m"})
	require.NoError(t, err)
	require.Len(t, resp.GetServices(), 2)
	steady, screen := resp.GetServices()[0], resp.GetServices()[1]
	assert.Zero(t, steady.GetRestarts())
	assert.Nil(t, steady.GetLastEnd())
	assert.Equal(t, uint32(3), screen.GetRestarts())
	assert.Equal(t, "service/p/screen/4", screen.GetLastEnd().GetExecId())
	assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED, screen.GetLastEnd().GetStatus())
	assert.Equal(t, int32(9), screen.GetLastEnd().GetTermSignal())
}
