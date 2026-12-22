package linux_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck/linux"
)

func TestFileSystem_ReadsTheNearestDirectoryThatExists(t *testing.T) {
	dir := t.TempDir()

	got, err := linux.Kernel{}.FileSystem(filepath.Join(dir, "not", "yet"))
	require.NoError(t, err)
	assert.Equal(t, dir, got.Dir)
	assert.NotEmpty(t, got.Type)

	got, err = linux.Kernel{}.FileSystem(dir)
	require.NoError(t, err)
	assert.Equal(t, dir, got.Dir, "a directory that exists is read itself")
}

func TestVerityEnables_LeavesNoFileBehind(t *testing.T) {
	dir := t.TempDir()

	_, err := linux.Kernel{}.VerityEnables(dir)
	require.NoError(t, err, "the file system answers yes or no")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}
