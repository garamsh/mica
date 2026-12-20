package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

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
		"an unknown field": strings.Replace(string(old), `"version": 1,`, `"version": 1, "comesLater": {"a": [1]},`, 1),
	} {
		t.Run(name, func(t *testing.T) {
			r, err := loadRecords(write(content))
			require.NoError(t, err)
			assert.Empty(t, r.Reported)
			require.Contains(t, r.Containers, "ctr-1")
			c := r.Containers["ctr-1"]
			assert.Nil(t, c.PluginLayers)
			require.NotNil(t, c.Memory)
			assert.True(t, c.Memory.Shrunk)
			assert.False(t, c.Memory.Grown)
			assert.Equal(t, "ctr-1-s1", c.Disk.Snapshot.ID)
		})
	}

	_, err = loadRecords(write(strings.Replace(string(old), `"version": 1,`, `"version": 2,`, 1)))
	assert.ErrorContains(t, err, "format version 2")
}
