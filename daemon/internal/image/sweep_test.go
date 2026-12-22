package image_test

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/daemon/internal/image"
	"github.com/garamsh/mvmd/daemon/internal/machine"
	"github.com/garamsh/mvmd/daemon/internal/pullrecord"
)

// The sweep removes what a crashed pull left, and nothing a listed image
// reaches.
func TestSweep_RemovesWhatACrashedPullLeftAndKeepsListedImages(t *testing.T) {
	r := newRig(t)
	kept := r.add("kept")
	require.NoError(t, r.pull(kept))
	crashed := r.add("crashed")
	r.store.Leave(crashed.Digest)
	require.Equal(t, 1, r.store.Staging(), "the setup did not leave a staging area")
	require.Equal(t, 1, r.store.Unreferenced(), "the setup did not leave a blob")

	require.NoError(t, r.svc.Sweep(t.Context()))

	assert.Zero(t, r.store.Staging())
	assert.Zero(t, r.store.Unreferenced())
	r.requireListed(t, kept)
	_, err := r.store.Locate(t.Context(), crashed.Digest)
	assert.ErrorIs(t, err, machine.ErrImageAbsent)
}

func TestSweep_FailureIsReported(t *testing.T) {
	r := newRig(t)
	r.store.Leave(r.add("crashed").Digest)
	r.failAt("sweep", errors.New("injected"))

	err := requireKind(t, r.svc.Sweep(t.Context()), machine.ErrFailed)

	assert.Contains(t, err.Reason, "injected")
	assert.Equal(t, 1, r.store.Staging(), "the leftover was removed by a sweep that failed")

	// The control: the same leftover goes once the sweep works.
	r.heal("sweep")
	require.NoError(t, r.svc.Sweep(t.Context()))
	assert.Zero(t, r.store.Staging())
}

// The sweep is its own operation: a pull does not run it.
func TestPull_DoesNotSweep(t *testing.T) {
	r := newRig(t)
	require.NoError(t, r.pull(r.add("one")))
	assert.Zero(t, r.calls("sweep"))

	require.NoError(t, r.svc.Sweep(t.Context()))
	assert.Equal(t, 1, r.calls("sweep"))
}

// The sweep drops the pull record of an image the cache no longer holds, and
// keeps the record of one it holds, or cannot say it does not.
func TestSweep_ForgetsThePullRecordsOfRemovedImages(t *testing.T) {
	records, err := pullrecord.New(t.TempDir())
	require.NoError(t, err)
	r := newRig(t, image.WithProvenance(records))
	kept, removed := r.add("kept"), r.add("removed")
	ctx := image.WithRegistryCredentials(t.Context(), image.RegistryCredentials{"registry.example": {Username: "org", Password: "pw"}})
	require.NoError(t, r.svc.Pull(ctx, kept))
	require.NoError(t, r.svc.Pull(ctx, removed))
	require.NoError(t, r.store.Remove(t.Context(), removed.Digest))
	public := func(ref image.Reference) bool {
		got, err := records.Get(t.Context(), ref.Digest)
		require.NoError(t, err)
		return got.Public
	}
	require.False(t, public(removed), "the setup left no record")

	r.failAt("locate", errors.New("injected"))
	require.NoError(t, r.svc.Sweep(t.Context()))
	assert.False(t, public(removed), "a record was dropped on an image the cache could not be asked about")

	r.heal("locate")
	require.NoError(t, r.svc.Sweep(t.Context()))
	assert.True(t, public(removed))
	assert.False(t, public(kept))
}
