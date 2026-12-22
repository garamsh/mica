package command_test

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPluginBuild_RefusesABaseWithoutADigest(t *testing.T) {
	_, err := run(t, "plugin", "build", t.TempDir(), "--base", "debian:12", "--output", t.TempDir(),
		"--runtime", "/nonexistent/micad.sock")
	require.ErrorContains(t, err, "repository@sha256")
}

func TestPluginBuild_RefusesAnOptionWithoutAValue(t *testing.T) {
	_, err := run(t, "plugin", "build", t.TempDir(), "--base", "r/b@sha256:"+zeros, "--option", "version",
		"--output", t.TempDir(), "--runtime", "/nonexistent/micad.sock")
	require.ErrorContains(t, err, "<id>=<value>")
}

func TestPluginBuild_RefusesAListenThatIsNoAddress(t *testing.T) {
	_, err := run(t, "plugin", "build", t.TempDir(), "--base", "r/b@sha256:"+zeros, "--listen", "6080",
		"--output", t.TempDir(), "--runtime", "/nonexistent/micad.sock")
	require.ErrorContains(t, err, "tcp:<port>")
}

func TestPluginPush_RefusesAKeyItCannotRead(t *testing.T) {
	_, err := run(t, "plugin", "push", t.TempDir(), "registry.example/plugins/node", "--sign-key", t.TempDir())
	require.Error(t, err)
}

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"
