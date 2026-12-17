package machine_test

import (
	"bytes"
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/machine/memory"
)

// Inspect reports the user the guest resolved for the entrypoint at its last
// boot: a started Machine's is the one its guest answered, a stopped or
// reopened Machine keeps it, a restored Machine's is the one its snapshot
// recorded, and a Machine with no answer has none.
func TestInspect_ReportsTheEntrypointsUserOfTheBoot(t *testing.T) {
	ctx := context.Background()
	asApp := func(s *machine.Spec) { s.User = "1000:2000" }
	app := &machine.IDs{UID: 1000, GID: 2000}

	t.Run("a Machine that never booted reports none", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateCreated)
		assert.Nil(t, e.requireState(t, "m", machine.StateCreated).Entrypoint)
	})

	t.Run("a started Machine reports the user its guest answered, and the record keeps it", func(t *testing.T) {
		e := newEnv()
		e.startedWith(t, "m", image, asApp)
		assert.Equal(t, app, e.requireState(t, "m", machine.StateRunning).Entrypoint)
		rec, _ := e.store.Record("m")
		assert.Equal(t, app, rec.Machine.Entrypoint, "the record keeps it")

		// Control: an entrypoint that names no user runs as root, 0:0.
		e.inState(t, "root", machine.StateRunning)
		assert.Equal(t, &machine.IDs{}, e.requireState(t, "root", machine.StateRunning).Entrypoint)
	})

	t.Run("a guest that answers no user leaves none", func(t *testing.T) {
		e := newEnv()
		e.startedWith(t, "m", image, func(s *machine.Spec) { s.User = "app" })
		assert.Nil(t, e.requireState(t, "m", machine.StateRunning).Entrypoint)
	})

	t.Run("a stopped Machine and a reopened daemon keep the user of the boot it took", func(t *testing.T) {
		e := newEnv()
		e.startedWith(t, "m", image, asApp)
		require.NoError(t, e.svc.Stop(ctx, "m", 0))
		assert.Equal(t, app, e.requireState(t, "m", machine.StateStopped).Entrypoint)

		m, err := e.reopened(t).Inspect(ctx, "m")
		require.NoError(t, err)
		assert.Equal(t, app, m.Entrypoint)
	})

	t.Run("a restored Machine reports the user its snapshot recorded", func(t *testing.T) {
		e := newEnv(snapshotCaps...)
		e.snapshottedWith(t, "src", asApp)
		got, _, err := e.snaps.Get(ctx, "snap")
		require.NoError(t, err)
		assert.Equal(t, app, got.Entrypoint, "the snapshot records it")

		require.NoError(t, e.svc.RestoreSnapshot(ctx, "new", "r-new", "snap", narrowPolicy))
		assert.Equal(t, app, e.requireState(t, "new", machine.StateRunning).Entrypoint)
	})

	t.Run("an OS-form Machine reports none", func(t *testing.T) {
		e, _ := osEnv(t)
		e.osCreated(t, "m")
		require.NoError(t, e.svc.Start(ctx, "m"))
		assert.Nil(t, e.requireState(t, "m", machine.StateRunning).Entrypoint)
	})
}

// A write and a patch that name an owner hand it to the guest, and one that
// names the id chown reads as "no change" is refused before any guest sees it.
func TestWriteFileAndPatchFile_Owner(t *testing.T) {
	ctx := context.Background()
	owner := &machine.IDs{UID: 1000, GID: 2000}
	base, expected := memory.Digest([]byte("old")), memory.Digest([]byte("new"))

	t.Run("the owner reaches the guest", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)

		require.NoError(t, e.svc.WriteFile(ctx, "m", "/w", owner, bytes.NewReader([]byte("new"))))
		got, ok := e.guest.Owner("m", "/w")
		require.True(t, ok, "the write named an owner")
		assert.Equal(t, *owner, got)

		e.guest.PutFile("m", "/p", "old")
		require.NoError(t, e.svc.PatchFile(ctx, "m", "/p", base, expected, owner, memory.Rewrite("old", "new")))
		got, ok = e.guest.Owner("m", "/p")
		require.True(t, ok, "the patch named an owner")
		assert.Equal(t, *owner, got)

		// Control: a write that names none hands the guest none.
		require.NoError(t, e.svc.WriteFile(ctx, "m", "/none", nil, bytes.NewReader([]byte("new"))))
		_, ok = e.guest.Owner("m", "/none")
		assert.False(t, ok)
	})

	t.Run("an owner is refused where the guest reported no user and reaches no guest", func(t *testing.T) {
		e := newEnv()
		e.startedWith(t, "m", image, func(s *machine.Spec) { s.User = "app" })
		e.guest.PutFile("m", "/f", "old")

		requireKind(t, e.svc.WriteFile(ctx, "m", "/f", owner, bytes.NewReader([]byte("new"))), machine.ErrPreconditionFailed)
		requireKind(t, e.svc.PatchFile(ctx, "m", "/f", base, expected, owner, memory.Rewrite("old", "new")), machine.ErrPreconditionFailed)
		got, _ := e.guest.File("m", "/f")
		assert.Equal(t, "old", got)

		// Control: the same calls naming no owner are taken.
		require.NoError(t, e.svc.PatchFile(ctx, "m", "/f", base, expected, nil, memory.Rewrite("old", "new")))
		require.NoError(t, e.svc.WriteFile(ctx, "m", "/f", nil, bytes.NewReader([]byte("new"))))
	})

	for _, refused := range []*machine.IDs{
		{UID: math.MaxUint32, GID: 2000},
		{UID: 1000, GID: math.MaxUint32},
	} {
		t.Run("an owner naming the no-change id is invalid and reaches no guest", func(t *testing.T) {
			e := newEnv()
			e.inState(t, "m", machine.StateRunning)
			e.guest.PutFile("m", "/f", "old")

			requireKind(t, e.svc.WriteFile(ctx, "m", "/f", refused, bytes.NewReader([]byte("new"))), machine.ErrInvalid)
			requireKind(t, e.svc.PatchFile(ctx, "m", "/f", base, expected, refused, memory.Rewrite("old", "new")), machine.ErrInvalid)
			got, _ := e.guest.File("m", "/f")
			assert.Equal(t, "old", got)
			_, ok := e.guest.Owner("m", "/f")
			assert.False(t, ok)

			// Control: the largest id that is one is accepted.
			largest := &machine.IDs{UID: math.MaxUint32 - 1, GID: math.MaxUint32 - 1}
			require.NoError(t, e.svc.WriteFile(ctx, "m", "/f", largest, bytes.NewReader([]byte("new"))))
		})
	}
}
