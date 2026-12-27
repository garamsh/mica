package firecracker_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSharedMemory_IsAPmemDeviceOverTheFileInTheVMMsRoot(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)
	before := len(f.seen())

	require.NoError(t, n.driver.AttachSharedMemory(context.Background(), "m1"))
	require.NoError(t, n.driver.DetachSharedMemory(context.Background(), "m1"))

	got := since(f, before)
	require.Len(t, got, 2)
	assert.Equal(t, "PUT /pmem/shared_memory", got[0].Method+" "+got[0].Path)
	assert.JSONEq(t, `{"id":"shared_memory","path_on_host":"/shared/memory","root_device":false,"read_only":false}`, got[0].Body)
	assert.Equal(t, "DELETE /pmem/shared_memory", got[1].Method+" "+got[1].Path)
}

func TestHasSharedMemory_IsWhatTheVMMsConfigurationHolds(t *testing.T) {
	n := newNode(t)
	f := &fakeAPI{}
	n.booted(f)
	for config, want := range map[string]bool{
		`{"drives":[]}`:                     false,
		`{"pmem":[{"id":"another"}]}`:       false,
		`{"pmem":[{"id":"shared_memory"}]}`: true,
	} {
		f.mu.Lock()
		f.answer = func(request) (int, string) { return http.StatusOK, config }
		f.mu.Unlock()
		has, err := n.driver.HasSharedMemory(context.Background(), "m1")
		require.NoError(t, err)
		assert.Equal(t, want, has, config)
	}
}
