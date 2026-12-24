package machine_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A Driver that refuses a snapshot, as one without the memory to write it
// does, leaves a Running Machine running and the outcome its own.
func TestSnapshot_ARefusedRunningMachineIsResumed(t *testing.T) {
	e := newEnv(allCaps...)
	e.inState(t, "m", machine.StateRunning)
	e.driver.FailAt("snapshot", fmt.Errorf("not enough memory: %w", machine.ErrPreconditionFailed))

	err := e.svc.Snapshot(context.Background(), "m", "s", "r")

	requireKind(t, err, machine.ErrPreconditionFailed)
	assert.ErrorContains(t, err, "not enough memory")
	m, err := e.svc.Inspect(context.Background(), "m")
	require.NoError(t, err)
	assert.Equal(t, machine.StateRunning, m.State)
	assert.Equal(t, 1, e.driver.Calls("resume"))
	assert.False(t, e.driver.Paused("m"))
}
