package machine_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A restore whose VMM could not be ended holds everything until a later pass
// ends it, and then nothing, with no call in between.
func TestEndPending_AFailedRestoreIsReleasedOnceItsVMMEnds(t *testing.T) {
	ctx := context.Background()
	e := newEnv(snapshotCaps...)
	e.snapshotted(t, "src", machine.StateRunning)
	e.guest.FailAt("catch-up", errBoom)
	e.sup.FailAt("terminate", errBoom)
	failure := e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy)
	requireKind(t, failure, machine.ErrFailed)

	machine.EndPending(ctx, e.svc)
	m := e.requireState(t, "new", machine.StateFaulted)
	assert.Contains(t, m.FailureReason, "could not be ended", "the reason stays while the VMM does")
	assert.True(t, e.net.Allocated("new"))

	e.sup.Heal("terminate")
	machine.EndPending(ctx, e.svc)
	e.requireNoMachine(t, "new")
	_, running := e.sup.Running("new")
	assert.False(t, running)
	assert.False(t, e.net.Allocated("new"))
	_, diskHeld := e.disks.Holds("new-root")
	assert.False(t, diskHeld)
	assert.False(t, e.sup.HasState("new"))
	assert.Equal(t, failure, e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy), "a repeat answers the first outcome")

	e.guest.Heal("catch-up")
	require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-again", "snap", narrowPolicy), "the identifier is free")
}

func TestEndPending_AMachineAStopCouldNotEndIsStopped(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	e.sup.FailAt("terminate", errBoom)
	require.Error(t, e.svc.ForceStop(ctx, "m"))
	e.requireState(t, "m", machine.StateFaulted)
	e.sup.Heal("terminate")

	// The mark is in the record: a micad started since goes on with it.
	e.svc = e.reopened(t)
	machine.EndPending(ctx, e.svc)

	m := e.requireState(t, "m", machine.StateStopped)
	assert.False(t, m.EndPending)
	e.requireStored(t, "m", machine.StateStopped)
	_, tapped := e.net.Applied("m")
	assert.False(t, tapped)
	require.NoError(t, e.svc.Start(ctx, "m"))
}

// A Machine Faulted for another reason may have a VMM that runs on: its reader
// decides. A Delete of it that could not end the VMM is the decision.
func TestEndPending_LeavesAMachineNobodyAskedToEnd(t *testing.T) {
	ctx := context.Background()
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	e.sup.FailAt("live", errBoom)
	e.svc = e.reopened(t)
	e.sup.Heal("live")

	machine.EndPending(ctx, e.svc)
	e.requireState(t, "m", machine.StateFaulted)
	_, running := e.sup.Running("m")
	assert.True(t, running)

	e.sup.FailAt("terminate", errBoom)
	require.Error(t, e.svc.Delete(ctx, "m"))
	e.sup.Heal("terminate")
	machine.EndPending(ctx, e.svc)
	e.requireState(t, "m", machine.StateStopped)
}

// Each pass finds the same VMM that does not end, and the log says so at a rate
// an operator can read.
func TestEndPending_LogsAVMMThatDoesNotEndAtALowRate(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	e := newEnvWith(nil, machine.TellingTimeBy(func() time.Time { return now }))
	e.inState(t, "m", machine.StateRunning)
	e.sup.FailAt("terminate", errBoom)
	require.Error(t, e.svc.ForceStop(ctx, "m"))

	logged, before := &bytes.Buffer{}, slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logged, nil)))
	t.Cleanup(func() { slog.SetDefault(before) })
	lines := func() int { return strings.Count(logged.String(), "still does not end") }
	for range 3 {
		machine.EndPending(ctx, e.svc)
	}
	assert.Equal(t, 1, lines())
	assert.Contains(t, logged.String(), errBoom.Error())
	now = now.Add(time.Hour)
	machine.EndPending(ctx, e.svc)
	assert.Equal(t, 2, lines())
}
