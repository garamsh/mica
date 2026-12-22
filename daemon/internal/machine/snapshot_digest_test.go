package machine_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A snapshot's reference is the digest of its manifest (ADR 0118 item 8):
// Restore and Delete snapshot take it alone or beside the identifier.
func TestSnapshotRef_TheDigestNamesTheSnapshot(t *testing.T) {
	ctx := context.Background()
	e := newEnv(snapshotCaps...)
	e.snapshotted(t, "src", machine.StateRunning)
	digest, err := e.svc.SnapshotDigest(ctx, "snap")
	require.NoError(t, err)
	require.NoError(t, machine.CheckSnapshotDigest(digest))
	other := "sha256:0000000000000000000000000000000000000000000000000000000000000000"

	requireKind(t, e.svc.RestoreSnapshotRef(ctx, "bad", "r-bad", machine.SnapshotRef{Digest: "sha256:XYZ"}, machine.RestoreOptions{}, narrowPolicy), machine.ErrInvalid)
	requireKind(t, e.svc.RestoreSnapshotRef(ctx, "none", "r-none", machine.SnapshotRef{Digest: other}, machine.RestoreOptions{}, narrowPolicy), machine.ErrNotFound)
	requireKind(t, e.svc.RestoreSnapshotRef(ctx, "mixed", "r-mixed", machine.SnapshotRef{ID: "snap", Digest: other}, machine.RestoreOptions{}, narrowPolicy), machine.ErrPreconditionFailed)
	e.requireNoMachine(t, "mixed")

	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "by-digest", "r-1", machine.SnapshotRef{Digest: digest}, machine.RestoreOptions{}, narrowPolicy))
	e.requireState(t, "by-digest", machine.StateRunning)
	require.NoError(t, e.svc.RestoreSnapshotRef(ctx, "by-both", "r-2", machine.SnapshotRef{ID: "snap", Digest: digest}, machine.RestoreOptions{}, narrowPolicy))
	e.requireState(t, "by-both", machine.StateRunning)

	listed, err := e.svc.ListSnapshots(ctx)
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, digest, listed[0].Digest, "a listing gives the reference")

	requireKind(t, e.svc.DeleteSnapshotRef(ctx, machine.SnapshotRef{ID: "snap", Digest: other}), machine.ErrPreconditionFailed)
	assert.Equal(t, []machine.SnapshotID{"snap"}, e.snaps.Held(), "a delete of another digest keeps the snapshot")
	require.NoError(t, e.svc.DeleteSnapshotRef(ctx, machine.SnapshotRef{Digest: other}), "a digest no snapshot has is an absent snapshot")
	require.NoError(t, e.svc.DeleteSnapshotRef(ctx, machine.SnapshotRef{Digest: digest}))
	assert.Empty(t, e.snaps.Held())
}
