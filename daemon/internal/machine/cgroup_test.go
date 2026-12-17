package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// Create takes a cgroup in either form of linux.cgroupsPath and keeps it as
// given; any other text is refused as invalid and makes nothing (RA-161).
func TestCreate_Cgroup(t *testing.T) {
	for _, bad := range []string{"relative", "/a/../b", "a.slice", "a--b.slice:p:n", "a.slice:p:"} {
		e := newEnv()
		spec := baseSpec()
		spec.Cgroup = bad
		err := e.svc.Create(context.Background(), "m", "r", spec)
		require.ErrorIs(t, err, machine.ErrInvalid, bad)
		assert.Contains(t, err.Error(), "cgroup", bad)
		e.requireNoMachine(t, "m")
	}

	e := newEnv()
	spec := baseSpec()
	spec.Cgroup = "kubepods-pod1.slice:cri-containerd:c1"
	require.NoError(t, e.svc.Create(context.Background(), "m", "r", spec))
	assert.Equal(t, spec.Cgroup, e.requireState(t, "m", machine.StateCreated).Cgroup)

	other := spec
	other.Cgroup = "/kubepods/pod1/c1"
	require.ErrorIs(t, e.svc.Create(context.Background(), "m", "r", other), machine.ErrConflict, "the same request with another cgroup")
}

// The Machine's cgroup reaches the supervisor with the process it starts.
func TestStart_PassesTheCgroupToTheSupervisor(t *testing.T) {
	e := newEnv()
	spec := baseSpec()
	spec.Cgroup = "/kubepods/pod1/c1"
	require.NoError(t, e.svc.Create(context.Background(), "m", "r", spec))
	require.NoError(t, e.svc.Start(context.Background(), "m"))
	process, running := e.sup.Running("m")
	require.True(t, running)
	assert.Equal(t, "/kubepods/pod1/c1", process.Cgroup)
}

// A VMM that ends on its own records the entrypoint's end the console log
// gives, kept in the State Store, and the next start clears it (RA-162).
func TestVMMEnd_RecordsTheEntrypointsEnd(t *testing.T) {
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	assert.Nil(t, e.requireState(t, "m", machine.StateRunning).EntrypointEnd)
	e.driver.WriteConsoleLog("m", agent+"entrypoint exited signal=15\n")
	e.observed(t, "m")

	m := e.requireState(t, "m", machine.StateStopped)
	require.NotNil(t, m.EntrypointEnd)
	assert.Equal(t, machine.ExecRecord{ID: "entrypoint", Status: machine.ExecExited, TermSignal: 15}, *m.EntrypointEnd)
	rec, ok := e.store.Record("m")
	require.True(t, ok)
	require.NotNil(t, rec.Machine.EntrypointEnd)
	assert.Equal(t, int32(15), rec.Machine.EntrypointEnd.TermSignal)

	require.NoError(t, e.svc.Start(context.Background(), "m"))
	assert.Nil(t, e.requireState(t, "m", machine.StateRunning).EntrypointEnd, "a start clears it")
}

// A VMM whose console log says nothing of the entrypoint records no end, and a
// Stop records none either.
func TestVMMEnd_NoLineRecordsNoEnd(t *testing.T) {
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	e.driver.WriteConsoleLog("m", "[    1] booted\n")
	e.observed(t, "m")
	assert.Nil(t, e.requireState(t, "m", machine.StateStopped).EntrypointEnd)

	e.inState(t, "n", machine.StateStopped)
	assert.Nil(t, e.requireState(t, "n", machine.StateStopped).EntrypointEnd)
}
