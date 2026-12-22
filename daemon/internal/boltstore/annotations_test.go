package boltstore_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// A Machine's annotations are stored with its record and with the request that
// created it, read back byte for byte after a restart, and absent from the
// record of a Machine that set none (ADR 0073).
func TestStore_KeepsTheAnnotations(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db := open(t, dir)

	annotations := map[string]string{
		"spec":    `{"a":"\u0000 not a NUL","b":["x"]}`,
		"empty":   "",
		"text":    "line\nbreak   ключ \xf0\x9f\x92\xa9 <&>",
		"a/b.c-d": "v",
	}
	set := pausedMachine()
	set.Annotations = annotations
	request := machine.Request{ID: "r1", Spec: set.Spec}
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "m", Machine: set, Request: request}))
	none := pausedMachine()
	none.ID = "none"
	require.NoError(t, db.Machines().Save(ctx, machine.Record{ID: "none", Machine: none}))
	require.NoError(t, db.Close())

	control, _ := storedBytes(t, dir, "none")
	assert.NotContains(t, control, "Annotations")

	db = open(t, dir)
	defer db.Close()
	got, err := db.Machines().Load(ctx)
	require.NoError(t, err)
	byID := map[machine.MachineID]machine.Record{}
	for _, r := range got {
		byID[r.ID] = r
	}
	assert.Equal(t, annotations, byID["m"].Machine.Annotations)
	assert.Equal(t, annotations, byID["m"].Request.Spec.Annotations)
	assert.Empty(t, byID["none"].Machine.Annotations)
}
