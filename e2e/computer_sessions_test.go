//go:build e2e_real

package e2e_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// The node agent serves the Computer contract's sessions of a Pod whose processes run in a real guest, on
// each Driver: the contract's conformance suite passes on both bindings, and a process, its input and a
// halt go on over a restart of the node agent. The node agent's side is a test of host/internal/node,
// which e2e/ cannot import, built as a program and run on this node's micad.
func TestE2E_TheNodeAgentServesTheSessionsOfARealGuest(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	n.arm(t)
	image := n.registry.publish("shell", []string{"/bin/sh"}, hostPrograms(t, "sh", "echo", "cat", "seq", "sleep"))

	cmd := exec.CommandContext(ctx, os.Getenv(envNodeTest), "-test.run=^TestRealVM_Sessions", "-test.v", "-test.parallel=4", "-test.timeout=18m")
	cmd.Dir = n.work
	cmd.Env = append(os.Environ(), "MICA_E2E_SOCKET="+n.socket, "MICA_E2E_IMAGE="+image.Repository+"@"+image.Digest)
	out, err := cmd.CombinedOutput()
	t.Logf("the node agent's side:\n%s", out)
	require.NoError(t, err)
	require.Contains(t, string(out), "--- PASS: TestRealVM_SessionsPassTheComputerContract", "the node agent's side ran no test")
}

// hostPrograms is a layer with programs of the host in /bin, each with the libraries it loads where it
// looks for them.
func hostPrograms(t *testing.T, names ...string) []byte {
	t.Helper()
	at := map[string]string{}
	for _, name := range names {
		program, err := exec.LookPath(name)
		require.NoError(t, err)
		at["/bin/"+name] = program
		libraries, err := exec.Command("ldd", program).Output()
		require.NoError(t, err, "ldd %s", program)
		for word := range strings.FieldsSeq(string(libraries)) {
			if filepath.IsAbs(word) {
				at[word] = word
			}
		}
	}
	var entries []entry
	made := map[string]bool{"/": true}
	var makeDir func(string)
	makeDir = func(path string) {
		if !made[path] {
			made[path] = true
			makeDir(filepath.Dir(path))
			entries = append(entries, dir(path[1:]))
		}
	}
	for path, source := range at {
		data, err := os.ReadFile(source)
		require.NoError(t, err)
		makeDir(filepath.Dir(path))
		entries = append(entries, executable(path[1:], string(data)))
	}
	return layer(entries...)
}
