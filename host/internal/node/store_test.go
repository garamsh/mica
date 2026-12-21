package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A state file the node agent wrote before #1271, which has none of the
// optional fields added since (reported, pluginLayers, grown), is read at
// the same format version, each absent field its zero value, and a field
// the reader does not know is ignored. The control is a file of another
// format version, which is refused.
func TestAStateFileFromBeforeTheOptionalFieldsIsRead(t *testing.T) {
	old, err := os.ReadFile(filepath.Join("testdata", "state-before-1271.json"))
	require.NoError(t, err)
	require.NotContains(t, string(old), `"reported"`, "the setup: the file has none of the later fields")
	require.NotContains(t, string(old), `"pluginLayers"`, "the setup: the file has none of the later fields")
	require.NotContains(t, string(old), `"grown"`, "the setup: the file has none of the later fields")
	write := func(content string) string {
		path := filepath.Join(t.TempDir(), "state.json")
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		return path
	}

	for name, content := range map[string]string{
		"as written":       string(old),
		"an unknown field": strings.Replace(string(old), `"version": 2,`, `"version": 2, "comesLater": {"a": [1]},`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			r, _, err := loadRecords(write(content), time.Now())
			require.NoError(t, err)
			assert.Empty(t, r.Reported)
			require.Contains(t, r.Containers, "sb-1")
			c := r.Containers["sb-1"]
			assert.Nil(t, c.PluginLayers)
			require.NotNil(t, c.Memory)
			assert.True(t, c.Memory.Shrunk)
			assert.False(t, c.Memory.Grown)
			assert.Equal(t, "sb-1-s1", c.Disk.Snapshot.ID)
			assert.Equal(t, "ws", r.Containers["ctr-1"].KubernetesName)
		})
	}

	_, _, err = loadRecords(write(strings.Replace(string(old), `"version": 2,`, `"version": 3,`, 1)), time.Now())
	assert.ErrorContains(t, err, "format version 3", "a version newer than the reader's is refused")
}

// A state file of the one-container format (version 1) is set aside under a
// name of its own and the records read are empty, so the node agent starts
// where the upgrade left it instead of refusing the file.
func TestAOneContainerStateFileIsSetAsideAndTheRecordsStartEmpty(t *testing.T) {
	old, err := os.ReadFile(filepath.Join("testdata", "state-before-1271.json"))
	require.NoError(t, err)
	v1 := strings.Replace(string(old), `"version": 2,`, `"version": 1,`, 1)
	require.NotEqual(t, string(old), v1, "the setup: the file is of version 1")
	path := filepath.Join(t.TempDir(), "state.json")
	require.NoError(t, os.WriteFile(path, []byte(v1), 0o600))
	now := time.Date(2026, 12, 21, 1, 2, 3, 0, time.UTC)

	r, setAside, err := loadRecords(path, now)
	require.NoError(t, err)
	assert.Equal(t, path+".v1-2026-12-21T010203Z", setAside)
	assert.Empty(t, r.Containers)
	assert.Equal(t, recordsVersion, r.Version)
	assert.Equal(t, uint32(firstPID), r.NextPID)
	assert.NoFileExists(t, path)
	kept, err := os.ReadFile(setAside)
	require.NoError(t, err)
	assert.Equal(t, v1, string(kept), "the set-aside file is the one found")

	require.NoError(t, r.save(path))
	again, setAside, err := loadRecords(path, now)
	require.NoError(t, err)
	assert.Empty(t, setAside, "the file written after the migration is read as it is")
	assert.Empty(t, again.Containers)
}
