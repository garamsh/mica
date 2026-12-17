package machine_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// The node remembers a bounded number of failed attempts that left no
// Machine, and forgets the earliest first; a Machine that exists keeps its
// request ID whatever the count (ADR 0164).
func TestFailedAttempts_PastTheMostKeptTheEarliestIsForgotten(t *testing.T) {
	e := newEnvWith(nil, machine.WithFailedAttemptsKept(2))
	ctx := context.Background()
	e.created(t, "kept")

	e.disks.FailAt("create-root", errBoom)
	first := e.svc.Create(ctx, "f1", "r1", baseSpec())
	requireKind(t, first, machine.ErrFailed)
	for i := 2; i <= 3; i++ {
		e.clock.Set(e.clock.Now().Add(time.Second))
		requireKind(t, e.svc.Create(ctx, machine.MachineID(fmt.Sprintf("f%d", i)), machine.RequestID(fmt.Sprintf("r%d", i)), baseSpec()), machine.ErrFailed)
	}
	e.disks.Heal("create-root")

	_, recorded := e.store.Record("f1")
	assert.False(t, recorded, "the earliest failure is forgotten in the State Store")
	for _, id := range []machine.MachineID{"f2", "f3"} {
		rec, ok := e.store.Record(id)
		require.True(t, ok, "%s is still remembered", id)
		assert.False(t, rec.Request.FailedAt.IsZero(), "the time of the failure is recorded")
	}

	// A repeat of a remembered failure returns it and runs nothing; a repeat of
	// the forgotten one is a new attempt, which now succeeds.
	creates := e.disks.Calls("create-root")
	requireKind(t, e.svc.Create(ctx, "f3", "r3", baseSpec()), machine.ErrFailed)
	assert.Equal(t, creates, e.disks.Calls("create-root"))
	require.NoError(t, e.svc.Create(ctx, "f1", "r1", baseSpec()))

	// The Machine that exists was never among them.
	e.requireState(t, "kept", machine.StateCreated)
	require.NoError(t, e.svc.Create(ctx, "kept", request("kept"), func() machine.Spec { s := baseSpec(); s.Ceiling = e.ceiling; return s }()), "its request ID is still remembered")
}

// A failed restore counts among the failed attempts as a failed create does.
func TestFailedAttempts_AFailedRestoreCounts(t *testing.T) {
	e := newEnvWith(snapshotCaps, machine.WithFailedAttemptsKept(1))
	ctx := context.Background()
	e.snapshotted(t, "src", machine.StateRunning)

	e.disks.FailAt("create-root", errBoom)
	requireKind(t, e.svc.Create(ctx, "f1", "r1", baseSpec()), machine.ErrFailed)
	e.disks.Heal("create-root")
	e.clock.Set(e.clock.Now().Add(time.Second))
	e.net.FailAt("allocate", errBoom)
	requireKind(t, e.svc.RestoreSnapshot(ctx, "f2", "r2", "snap", narrowPolicy), machine.ErrFailed)
	e.net.Heal("allocate")

	_, f1 := e.store.Record("f1")
	assert.False(t, f1, "the create's failure is the earlier one, so it is forgotten")
	rec, f2 := e.store.Record("f2")
	require.True(t, f2)
	assert.False(t, rec.Request.FailedAt.IsZero())
	e.requireState(t, "src", machine.StateRunning)
}
