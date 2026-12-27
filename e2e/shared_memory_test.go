//go:build e2e_real

package e2e_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/handover"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A program in the guest maps the memory its Machine shares, and writes and reads it there: the host
// reads what it wrote, and the next program that maps it finds it. A guest kernel without
// CONFIG_FS_DAX has the device and refuses every map of it.
func TestE2E_AGuestProgramMapsTheSharedMemory(t *testing.T) {
	n := startNodeWith(t, func(n *node, config map[string]any) {
		config["shared_memory"] = map[string]any{"directory": filepath.Join(n.work, "shared-memory"), "max_bytes": 256 << 20}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	n.startRunning(t, ctx, "shared")
	_, err := n.client.AttachSharedMemory(ctx, &v1alpha2.AttachSharedMemoryRequest{MachineId: "shared", SizeBytes: 2 << 20})
	require.NoError(t, err)
	opened, err := n.client.OpenSharedMemory(ctx, &v1alpha2.OpenSharedMemoryRequest{MachineId: "shared"})
	require.NoError(t, err)
	memory, err := handover.Receive(ctx, handover.Socket(n.socket), opened.GetTicket())
	require.NoError(t, err)
	defer memory.Close()

	was := ""
	for _, line := range []string{"written first", "written second"} {
		out, code := n.exec(t, ctx, "shared", strings.ReplaceAll(line, " ", "-"), "/bin/entry", "map-dax", "/dev/dax0.0", line)
		require.Equal(t, int32(0), code, "the guest printed %q", out)
		assert.Equal(t, was, strings.TrimSpace(out), "what the guest read")
		got := make([]byte, len(line)+1)
		_, err := memory.ReadAt(got, int64(opened.GetOffsetBytes()))
		require.NoError(t, err)
		assert.Equal(t, line+"\n", string(got), "what the host read")
		was = line
	}
}
