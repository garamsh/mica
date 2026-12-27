//go:build e2e_real

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The pictures of a monitor's driver in the guest reach the node agent through the memory the two share
// and the confined process that reads it, on each Driver: from a first start, after a sleep in memory,
// after a wake from the node's disk, and in a copy of the VM beside the first. The node agent's side is
// a test of host/internal/node, which e2e/ cannot import, built as a program and run on this node's
// micad.
func TestE2E_FramesOfAGuestReachTheNodeAgent(t *testing.T) {
	n := startNodeWith(t, func(n *node, config map[string]any) {
		config["shared_memory"] = map[string]any{"directory": filepath.Join(n.work, "shared-memory"), "max_bytes": 256 << 20}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	pulled := n.pullEntry(t, "monitor", []string{"monitor", "5003"})
	n.runMachine(t, ctx, createRequest("screen", pulled.Digest))
	require.Equal(t, "monitor 5003\n", n.entrypointOutput(t, ctx, "screen"))

	// The process's root is the directory its program is alone in.
	dir := filepath.Join(n.work, "device-reader")
	require.NoError(t, os.Mkdir(dir, 0o755))
	reader := copyFile(t, os.Getenv(envDeviceReader), filepath.Join(dir, "mica-device-reader"), 0o755)
	cgroup := "/sys/fs/cgroup/" + filepath.Base(n.work) + "-devices"
	t.Cleanup(func() { killCgroup(cgroup); removeCgroup(cgroup) })

	cmd := exec.CommandContext(ctx, os.Getenv(envNodeTest), "-test.run=^TestRealVM_FramesCrossAndGoOnAfterASleepAndInACopy$", "-test.v", "-test.timeout=10m")
	cmd.Dir = n.work
	cmd.Env = append(os.Environ(), "MICA_E2E_SOCKET="+n.socket, "MICA_E2E_MACHINE=screen", "MICA_E2E_READER="+reader, "MICA_E2E_READER_CGROUP="+cgroup)
	out, err := cmd.CombinedOutput()
	t.Logf("the node agent's side:\n%s", out)
	require.NoError(t, err)
	require.Contains(t, string(out), "--- PASS: TestRealVM_", "the node agent's side ran no test")
}
