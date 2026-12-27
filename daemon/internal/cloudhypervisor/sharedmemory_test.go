package cloudhypervisor_test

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
	// A removal takes the device out of the configuration at once, and out of the tree when the
	// guest has ejected it, which here takes the VMM one more look.
	held, ejecting := false, false
	f.mu.Lock()
	f.answer = func(r request) (int, string) {
		switch {
		case r.Path == "/vm.add-pmem":
			held = true
		case r.Path == "/vm.remove-device":
			held, ejecting = false, true
		case ejecting:
			ejecting = false
			return http.StatusOK, `{"config":{},"device_tree":{"shared_memory":{}}}`
		case held:
			return http.StatusOK, `{"config":{"pmem":[{"id":"shared_memory","file":"/shared/memory"}]},"device_tree":{"shared_memory":{}}}`
		default:
			return http.StatusOK, `{"config":{},"device_tree":{}}`
		}
		return http.StatusNoContent, ""
	}
	f.mu.Unlock()
	ctx := context.Background()
	holds := func() bool {
		has, err := n.driver.HasSharedMemory(ctx, "m1")
		require.NoError(t, err)
		return has
	}

	require.False(t, holds())
	require.NoError(t, n.driver.AttachSharedMemory(ctx, "m1"))
	require.True(t, holds())
	require.NoError(t, n.driver.DetachSharedMemory(ctx, "m1"))
	require.False(t, holds())
	require.NoError(t, n.driver.DetachSharedMemory(ctx, "m1"), "a repeat asks for no second removal")
	f.mu.Lock()
	ejecting = true
	f.mu.Unlock()
	require.True(t, holds(), "the VMM has the file until the guest has ejected the device")

	var changes []request
	for _, r := range since(f, before) {
		if r.Method == "PUT" {
			changes = append(changes, r)
		}
	}
	require.Len(t, changes, 2)
	assert.Equal(t, "/vm.add-pmem", changes[0].Path)
	assert.JSONEq(t, `{"id":"shared_memory","file":"/shared/memory"}`, changes[0].Body)
	assert.Equal(t, "/vm.remove-device", changes[1].Path)
	assert.JSONEq(t, `{"id":"shared_memory"}`, changes[1].Body)
}
