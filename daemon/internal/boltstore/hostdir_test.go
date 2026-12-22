package boltstore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A Machine's host directory is stored with its record, read back whole after a
// restart, and absent from the record of a Machine that has none (ADR 0110).
func TestStore_KeepsTheHostDirectory(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := open(t, dir)

	want := &machine.HostDirectory{Path: "/srv/share/a", MountPath: "/work", UID: 1001, GID: 1002}
	set := pausedMachine()
	set.HostDirectory = want
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "m", Machine: set}))
	none := pausedMachine()
	none.ID = "none"
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "none", Machine: none}))
	require.NoError(t, db.Close())

	control, _ := storedBytes(t, dir, "none")
	assert.NotContains(t, control, "HostDirectory")

	db = open(t, dir)
	defer db.Close()
	got, err := db.Machines().Load(ctx)
	require.NoError(t, err)
	byID := map[machine.MachineID]machine.Record{}
	for _, r := range got {
		byID[r.ID] = r
	}
	assert.Equal(t, want, byID["m"].Machine.HostDirectory)
	assert.Nil(t, byID["none"].Machine.HostDirectory)
}
