package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// Two Machines restored from one snapshot with a hostname each are told their
// own hostname, a machine ID of 32 hex digits that differs between them, and
// entropy that differs; a restore with none keeps the snapshot's identity, a
// hostname that is not a DNS label is refused before anything is made, and
// the same request with another hostname is a conflict (ADR 0172).
func TestRestore_NewIdentity(t *testing.T) {
	ctx := context.Background()
	e := newEnv(snapshotCaps...)
	require.NoError(t, e.svc.Create(ctx, "tmpl", "r-tmpl", baseSpec()))
	require.NoError(t, e.svc.Start(ctx, "tmpl"))
	require.NoError(t, e.svc.Snapshot(ctx, "tmpl", "snap", "r-snap"))
	ref := machine.SnapshotRef{ID: "snap"}

	for _, bad := range []string{"Upper", "-lead", "trail-", "dot.ted", string(make([]byte, 64))} {
		err := e.svc.RestoreSnapshotRef(ctx, "bad", "r-bad", ref, machine.RestoreOptions{Hostname: bad}, narrowPolicy)
		require.ErrorIs(t, err, machine.ErrInvalid, bad)
		assert.Contains(t, err.Error(), "hostname")
		e.requireNoMachine(t, "bad")
	}

	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "a", "r-a", ref, machine.RestoreOptions{Hostname: "ws-a"}, narrowPolicy))
	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "b", "r-b", ref, machine.RestoreOptions{Hostname: "ws-b"}, narrowPolicy))
	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "wake", "r-wake", ref, machine.RestoreOptions{}, narrowPolicy))

	a, b, wake := e.guest.CatchUps("a"), e.guest.CatchUps("b"), e.guest.CatchUps("wake")
	require.Len(t, a, 1)
	require.Len(t, b, 1)
	require.Len(t, wake, 1)
	require.NotNil(t, a[0].Identity)
	require.NotNil(t, b[0].Identity)
	assert.Equal(t, "ws-a", a[0].Identity.Hostname)
	assert.Equal(t, "ws-b", b[0].Identity.Hostname)
	assert.Regexp(t, `^[0-9a-f]{32}$`, a[0].Identity.MachineID)
	assert.NotEqual(t, a[0].Identity.MachineID, b[0].Identity.MachineID, "each restore draws its own machine ID")
	assert.NotEqual(t, a[0].Entropy, b[0].Entropy, "each restore reseeds with its own bytes")
	assert.Nil(t, wake[0].Identity, "a restore with no hostname keeps the snapshot's identity")
	assert.Equal(t, "ws-a", e.requireState(t, "a", machine.StateRunning).Hostname)
	assert.True(t, e.driver.RestoredWith("a").NewIdentity, "the Driver is told the restore gives a new identity (ADR 0181)")
	assert.False(t, e.driver.RestoredWith("wake").NewIdentity)

	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "a", "r-a", ref, machine.RestoreOptions{Hostname: "ws-a"}, narrowPolicy), "the same request again")
	require.ErrorIs(t, e.svc.RestoreSnapshotRef(ctx, "a", "r-a", ref, machine.RestoreOptions{Hostname: "ws-c"}, narrowPolicy), machine.ErrConflict)
}
