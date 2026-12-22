//go:build e2e_real

package e2e_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A rollout of the mica-node DaemonSet restarts the node agent and the handler's micad beside it,
// and a running Pod's VM outlives it (ADR 0118 item 2, ADR 0197, ADR 0201): the node agent's stop
// does not wait on the shim's open Waits, the new node agent starts while micad is still down and
// waits for its socket, and containerd, through the shim, takes neither the sandbox nor its
// container for ended. The Pod's VM is the same Machine, still running, and an exec reaches it. An
// exec whose reader is in the middle of its output meanwhile gets the rest of it (#1386).
func TestE2E_APodsVMOutlivesARestartOfTheNodeAgentAndItsMicad(t *testing.T) {
	n := startNode(t)
	handler := handlers[driver.driver]
	require.NotEmpty(t, handler, "the handler of Driver %s", driver.driver)
	program, err := entryProgram()
	require.NoError(t, err)
	image := n.registry.publish("pod", []string{"/bin/entry"}, layer(dir("bin"), executable("bin/entry", string(program))))
	imageRef := image.Repository + "@" + image.Digest

	agent := startNodeAgent(t, n, handler)
	cri := startContainerd(t, n, handler, imageRef)
	cri.run(t, "pull", imageRef)
	podCgroup := makePodCgroup(t, n)
	pod := cri.writeJSON(t, "pod.json", map[string]any{
		"metadata":      map[string]any{"name": "pod", "namespace": "e2e", "uid": fmt.Sprintf("e2e-%d", time.Now().UnixNano()), "attempt": 0},
		"log_directory": filepath.Join(cri.dir, "pod-logs"),
		"linux": map[string]any{
			"cgroup_parent":    podCgroup,
			"security_context": map[string]any{"namespace_options": map[string]any{"network": 2}},
		},
	})
	container := cri.writeJSON(t, "container.json", map[string]any{
		"metadata": map[string]any{"name": "main", "attempt": 0},
		"image":    map[string]any{"image": imageRef},
		"log_path": "main.log",
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	defer cancel()

	podID := cri.run(t, "runp", "--runtime", handler, pod)
	ctrID := cri.run(t, "create", podID, container, pod)
	cri.run(t, "--timeout", startTimeout.String(), "start", ctrID)
	require.Equal(t, "CONTAINER_RUNNING", cri.containerState(t, ctrID), "setup: the container runs before the restart")

	// Longer than what the guest and the pipes on the way hold, so the command is still writing.
	const long = 64 << 20
	across, got := cri.execOutput(ctx, t, ctrID, "/bin/entry", "noise", strconv.Itoa(long)), sha256.New()
	_, err = io.CopyN(got, across.stdout, 1<<20)
	require.NoError(t, err)

	// Input goes on too: the command waits for its reader, so input is on every part of the way.
	echoed := cri.execCommand(ctx, "exec", "-i", ctrID, "/bin/entry", "copy")
	echoed.cmd.Stdin = io.LimitReader(rand.NewChaCha8([32]byte{}), long)
	echoed.start(t)
	back := sha256.New()
	_, err = io.CopyN(back, echoed.stdout, 1<<20)
	require.NoError(t, err)

	// The node agent's stop, as the kubelet's at a rollout: a SIGTERM, and the Pod's grace of 30
	// seconds before a kill. The shim holds a Wait open on the sandbox and on the container.
	began := time.Now()
	require.NoError(t, agent.cmd.Process.Signal(syscall.SIGTERM))
	select {
	case <-agent.exited:
	case <-time.After(30 * time.Second):
		t.Fatal("the node agent's stop waits on the shim's open calls until the kubelet would kill it")
	}
	assert.Less(t, time.Since(began), 15*time.Second, "the node agent's stop closes the shim's calls after its grace")
	n.stopDaemon()

	// The new node agent starts before micad serves its socket, as beside it in the DaemonSet's Pod.
	restarted := runNodeAgent(t, n, handler, "mica-node-restarted.log")
	time.Sleep(2 * time.Second)
	select {
	case <-restarted.exited:
		t.Fatal("the node agent exits while its handler's micad is not serving yet")
	default:
	}
	n.startDaemon()
	restarted.waitServing(t)

	// containerd's view, after the shim has had time to ask again and to raise any exit.
	time.Sleep(10 * time.Second)
	assert.Equal(t, "SANDBOX_READY", cri.podState(t, podID), "containerd does not take the sandbox for ended")
	assert.Equal(t, "CONTAINER_RUNNING", cri.containerState(t, ctrID), "nor the container")
	vm, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: podID})
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, vm.GetMachine().GetState(), "the Pod's VM runs on")
	assert.Equal(t, "after the restart", cri.run(t, "exec", ctrID, "/bin/entry", "echo", "after", "the", "restart"))
	rest, err := io.Copy(got, across.stdout)
	require.NoError(t, err)
	across.wait(t)
	assert.Equal(t, int64(long-1<<20), rest, "the output that followed the restart")
	assert.Equal(t, noiseSum(t, long), hex.EncodeToString(got.Sum(nil)), "the SHA-256 of the output across the restart")
	rest, err = io.Copy(back, echoed.stdout)
	require.NoError(t, err)
	echoed.wait(t)
	assert.Equal(t, int64(long-1<<20), rest, "the input that came back after the restart")
	assert.Equal(t, noiseSum(t, long), hex.EncodeToString(back.Sum(nil)), "the SHA-256 of the input across the restart")
	assert.NotContains(t, string(readFile(t, restarted.logFile)), "ended with no exit of its own")

	cri.run(t, "stop", "--timeout", "30", ctrID)
	cri.run(t, "rm", ctrID)
	cri.run(t, "stopp", podID)
	cri.run(t, "rmp", podID)
}

// podState is the CRI state containerd reports for the Pod's sandbox.
func (c *crictlClient) podState(t *testing.T, id string) string {
	t.Helper()
	out := c.run(t, "inspectp", "--output", "go-template", "--template", "{{.status.state}}", id)
	return strings.TrimSpace(out)
}
