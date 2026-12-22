package workspaceapi_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/workspaceapi"
)

func TestSuspendSnapshot_ReadsBackWhatItWrites(t *testing.T) {
	s := workspaceapi.SuspendSnapshot{Node: "n1", Handler: "mica-light", SnapshotID: "suspend-c1", Digest: "sha256:ab", ImageDigest: "sha256:cd"}
	got, err := workspaceapi.ParseSuspendSnapshot(s.String())
	require.NoError(t, err)
	assert.Equal(t, s, got)
}

func TestSuspendSnapshot_RefusesOneThatNamesNoSnapshot(t *testing.T) {
	for name, value := range map[string]string{
		"not JSON":    "suspend-c1",
		"no node":     `{"handler":"h","snapshotId":"s","digest":"d"}`,
		"no handler":  `{"node":"n","snapshotId":"s","digest":"d"}`,
		"no snapshot": `{"node":"n","handler":"h","digest":"d"}`,
		"no digest":   `{"node":"n","handler":"h","snapshotId":"s"}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := workspaceapi.ParseSuspendSnapshot(value)
			assert.ErrorContains(t, err, workspaceapi.AnnotationSuspendSnapshot)
		})
	}
	// The control: the same value with all four is read.
	_, err := workspaceapi.ParseSuspendSnapshot(`{"node":"n","handler":"h","snapshotId":"s","digest":"d"}`)
	require.NoError(t, err)
}
