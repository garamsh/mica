package command_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemovedSpellings_AreRefusedAsUnknownFlags(t *testing.T) {
	dep := newDeployment(t)
	apiAuthority(t, dep)
	node := newFakeNode(t, dep)
	for _, args := range [][]string{
		{"version", "--config", node.clientFile(t, dep, "reader"), "--node", node.addr()},
	} {
		out, err := run(t, args...)
		require.Error(t, err, "%v: %s", args, out)
		assert.Contains(t, out, "unknown flag", args)
	}
	assert.Empty(t, node.requests)
}

// No person makes an authority of the APIs (naru ADR 0125 item 8): the commands that wrote the Node API's
// and the host API's authorities and their client files are gone, and gen node reads no authorities'
// directory.
func TestRun_TheAuthorityAndClientFileCommandsAreGone(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"gen", "api-ca", "--ca-dir", dir},
		{"gen", "host-ca", "--ca-dir", dir},
		{"gen", "api-client", "--ca-dir", dir, "--role", "admin", "--endpoint", "192.168.0.10", "--out", filepath.Join(dir, "a.yaml")},
		{"gen", "host-client", "--ca-dir", dir, "--role", "provisioner", "--endpoint", "192.168.0.10", "--out", filepath.Join(dir, "h.yaml")},
		{"gen", "node", "--ca-dir", dir, "--name", "node-1", "--address", "192.168.0.10/24",
			"--machine-prefix", "10.200.1.0/24", "--firecracker-sha256", strings.Repeat("7", 64), "--out", filepath.Join(dir, "n.yaml")},
		append([]string{"gen", "node", "--name", "node-1", "--address", "192.168.0.10/24", "--machine-prefix", "10.200.1.0/24",
			"--firecracker-sha256", strings.Repeat("7", 64), "--out", filepath.Join(dir, "n.yaml"), "--host-client-ca", filepath.Join(dir, "ca.pem")},
			hostFlags("192.168.0.10")...),
	} {
		out, err := run(t, args...)
		require.Error(t, err, "%v: %s", args, out)
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was written")
}

// naru runs no cluster on its Nodes (naru ADR 0114): the commands of the cluster's authority, tokens and
// topology are gone, and gen node takes none of their flags.
func TestRun_TheClusterCommandsAndFlagsAreGone(t *testing.T) {
	dep := newDeployment(t)
	node := []string{"gen", "node", "--name", "node-1", "--address", "192.168.0.10/24",
		"--machine-prefix", "10.200.1.0/24", "--firecracker-sha256", strings.Repeat("7", 64), "--out", filepath.Join(t.TempDir(), "n.yaml")}
	_, err := run(t, node...)
	require.NoError(t, err, "the control: gen node without them is accepted")
	for _, args := range [][]string{
		{"gen", "ca", "--ca-dir", dep.ca},
		{"gen", "client", "--ca-dir", dep.ca, "--cn", "alice", "--out", t.TempDir()},
		{"gen", "etcd-client", "--ca-dir", dep.ca, "--out", t.TempDir()},
		{"gen", "token", "--ca-dir", dep.ca, "--name", "node-2"},
		{"token", "create", "--ca-dir", dep.ca, "--name", "node-2"},
		{"topology"},
		append(slices.Clone(node), "--control-plane"),
		append(slices.Clone(node), "--api-server", "192.168.0.10"),
		append(slices.Clone(node), "--pairs-as-files"),
		append(slices.Clone(node), "--disable", "etcd"),
	} {
		out, err := run(t, args...)
		assert.Error(t, err, "%v: %s", args, out)
	}
}

// No Node takes an IAM Roles Anywhere profile (ADR 0100): gen node refuses each of the four --aws
// flags as a flag it does not know, and writes nothing.
func TestRun_TheAWSFlagsAreGone(t *testing.T) {
	dir := t.TempDir()
	node := []string{"gen", "node", "--name", "node-1", "--address", "192.168.0.10/24",
		"--machine-prefix", "10.200.1.0/24", "--firecracker-sha256", strings.Repeat("7", 64), "--out", filepath.Join(dir, "n.yaml")}
	for _, cmd := range [][]string{node} {
		out, err := run(t, cmd...)
		require.NoError(t, err, "the control: %v without them is accepted: %s", cmd[:2], out)
	}
	require.NoError(t, os.Remove(filepath.Join(dir, "n.yaml")))
	for _, cmd := range [][]string{node} {
		for _, flag := range []string{"--aws-region", "--aws-trust-anchor", "--aws-profile", "--aws-role"} {
			out, err := run(t, append(slices.Clone(cmd), flag, "x")...)
			require.Error(t, err, "%v %s: %s", cmd[:2], flag, out)
			assert.Contains(t, out, "unknown flag: "+flag)
		}
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing was written")
}
