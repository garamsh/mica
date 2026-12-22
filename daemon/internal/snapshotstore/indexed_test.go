package snapshotstore_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/machine"
)

// readIndex reads the StateIndex given in place of the state file at path.
func readIndex(t *testing.T, path string) machine.StateIndex {
	t.Helper()
	var idx machine.StateIndex
	require.NoError(t, json.Unmarshal(read(t, path+machine.StateIndexSuffix), &idx))
	return idx
}

func TestGet_GivesAnIndexedStateFileAsItsChunks(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head-a", "tail-a", "a")))

	_, files, err := s.Get(ctx, "a", "mem.snap")
	require.NoError(t, err)
	require.Len(t, files.State, 2)
	assert.NoFileExists(t, files.State[0], "an indexed state file is not unpacked")
	assert.Equal(t, "vm.state-a", string(read(t, files.State[1])), "the others are")

	idx := readIndex(t, files.State[0])
	want := []byte("mem.snap-a")
	assert.Equal(t, int64(len(want)), idx.SizeBytes)
	require.Len(t, idx.Chunks, 1)
	c := idx.Chunks[0]
	sum := sha256.Sum256(want)
	assert.Equal(t, machine.StateChunk{Offset: 0, SizeBytes: int64(len(want)), SHA256: hex.EncodeToString(sum[:]), Path: blobPath(f, "sha256:"+hex.EncodeToString(sum[:]))}, c)
	assert.Equal(t, want, read(t, c.Path), "the chunk is the stored blob")
	info, err := os.Stat(c.Path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), info.Mode().Perm(), "the Machine's user reads the chunk through its bind")
	info, err = os.Stat(files.State[0] + machine.StateIndexSuffix)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o444), info.Mode().Perm())
}

func TestGet_AddsWhatAnotherIndexedListLeftOut(t *testing.T) {
	f := newFixture(t)
	s := f.open(t)
	require.NoError(t, s.Put(ctx, snapshot("a"), f.files(t, "a", "head-a", "tail-a", "a")))

	_, indexed, err := s.Get(ctx, "a", "mem.snap")
	require.NoError(t, err)
	_, whole, err := s.Get(ctx, "a")
	require.NoError(t, err)
	assert.Equal(t, indexed.State, whole.State, "the paths are the snapshot's, whichever way it is asked")
	requireFiles(t, whole, "head-a", "tail-a", "a")

	_, files, err := s.Get(ctx, "a", "vm.state")
	require.NoError(t, err)
	assert.Equal(t, int64(len("vm.state-a")), readIndex(t, files.State[1]).SizeBytes)
	assert.FileExists(t, filepath.Join(filepath.Dir(files.State[0]), "mem.snap"+machine.StateIndexSuffix), "an index written before stays")
}
