package boltstore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// The names of the containers deleted while the Machine was not running are stored with the
// record, read back after a restart, and absent from the record of a Machine that has none.
func TestStore_KeepsTheDeletedLayers(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := open(t, dir)

	set := pausedMachine()
	set.DeletedLayers = []string{"setup", "web"}
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "m", Machine: set}))
	none := pausedMachine()
	none.ID = "none"
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "none", Machine: none}))
	require.NoError(t, db.Close())

	record, _ := storedBytes(t, dir, "m")
	assert.Contains(t, record, `"DeletedLayers":["setup","web"]`)
	control, _ := storedBytes(t, dir, "none")
	assert.NotContains(t, control, "DeletedLayers")

	db = open(t, dir)
	defer db.Close()
	got, err := db.Machines().Load(ctx)
	require.NoError(t, err)
	byID := map[machine.MachineID]machine.Record{}
	for _, r := range got {
		byID[r.ID] = r
	}
	assert.Equal(t, []string{"setup", "web"}, byID["m"].Machine.DeletedLayers)
	assert.Empty(t, byID["none"].Machine.DeletedLayers)
}
