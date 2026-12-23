//go:build kubernetes_real

package kubernetes_test

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExec_300MiBOfOutputArriveWhole(t *testing.T) {
	t.Parallel()
	startPod(t, "output", podSpec(busybox, 1000, ""))
	want, _, _ := strings.Cut(sh(t, "output", "head -c 314572800 /dev/urandom >/workspace/big; sha256sum /workspace/big"), " ")

	cmd := exec.CommandContext(t.Context(), "kubectl", "exec", "output", "--", "cat", "/workspace/big")
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	sum, begun := sha256.New(), time.Now()
	n, err := io.Copy(sum, stdout)
	require.NoError(t, err)
	require.NoError(t, cmd.Wait())
	t.Logf("%d bytes in %s", n, time.Since(begun).Round(time.Millisecond))
	assert.EqualValues(t, 300<<20, n)
	assert.Equal(t, want, hex.EncodeToString(sum.Sum(nil)))
	deletePod(t, "output")
}

// connectionLost matches what kubectl prints when the connection is reset or
// cut before the command's status reaches it, or what it prints when containerd loses the shim's
// connection while it waits for that status.
var connectionLost = regexp.MustCompile(`error reading from error stream: .*(connection reset by peer|websocket: close 1006 \(abnormal closure\): unexpected EOF)|failed while waiting for exec "[0-9a-f]+": rpc error: code = Unknown desc = ttrpc: closed`)

// A client that does not read holds its command's output back up to the guest. The suspend does not
// wait for it, and the client is told that its command was cut off.
func TestExec_AClientThatDoesNotReadHoldsUpNoSuspend(t *testing.T) {
	t.Parallel()
	const asked = 1 << 30
	v := newVolume(t, "blocked")
	startSandbox(t, "blocked", podSpec(busybox, 1000, v.name))
	sh(t, "blocked", "echo kept >/workspace/file")

	cmd := exec.CommandContext(t.Context(), "kubectl", "exec", "blocked", "--", "head", "-c", "1073741824", "/dev/zero")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	_, err = io.ReadFull(stdout, make([]byte, 1))
	require.NoError(t, err, "the setup: the command writes")
	// The buffers on the way fill, and the command stands still: it sleeps, and has not run since the
	// last look. One that has ended fails the look itself.
	var before string
	eventually(t, "the command is blocked", func() error {
		last := before
		before = sh(t, "blocked", "p=$(pidof head); grep -E '^State|ctxt_switches' /proc/$p/status")
		if before != last || !strings.Contains(before, "S (sleeping)") {
			return errRuns
		}
		return nil
	})
	t.Logf("blocked: %s", strings.Join(strings.Fields(before), " "))
	boot, n := bootID(t, "blocked"), count(t, "blocked")

	begun := time.Now()
	suspend(t, "blocked", nil)
	took := time.Since(begun)
	t.Logf("suspended in %s", took.Round(time.Millisecond))
	assert.Less(t, took, time.Minute)

	read := make(chan int64, 1)
	go func() {
		rest, _ := io.Copy(io.Discard, stdout)
		read <- rest
	}()
	select {
	case rest := <-read:
		assert.Less(t, rest+1, int64(asked), "the output was cut off")
	case <-time.After(time.Minute):
		require.Fail(t, "the client still waits a minute after the Pod is gone")
	}
	err = cmd.Wait()
	t.Logf("the client ended: %v: %s", err, stderr.String())
	// containerd can lose a status it was given on the way to a client that
	// reads slowly, which then ends with success or with a lost connection, so
	// both are let through. TestAnExecASuspendCutsOffWithItsOutputHeldBackEnds137
	// holds what containerd is answered. require.Error returns once upstream is fixed.
	const lost = "https://github.com/kubernetes/kubernetes/issues/142376"
	if err == nil {
		t.Log("the client ended with success: its status was lost, " + lost)
	} else {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		if exit.ExitCode() == 1 && connectionLost.MatchString(stderr.String()) {
			t.Log("the client lost its connection, and its status with it, " + lost)
		} else {
			assert.Equal(t, 137, exit.ExitCode(), stderr.String())
		}
	}

	resume(t, "blocked")
	requireMemory(t, "blocked", boot, n)
	assert.Equal(t, "kept\n", sh(t, "blocked", "cat /workspace/file"))
	must(t, "kubectl", "delete", "sandbox", "blocked")
}
