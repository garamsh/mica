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

// A gateway is named by its socket and its address together, and the address is one a VM's traffic
// can be sent to.
func TestPluginBuild_RefusesAGatewayHalfNamed(t *testing.T) {
	for want, args := range map[string][]string{
		`--egress-listen "" is not an IPv4 address`:        {"--egress-control", "/run/sluice.sock"},
		`--egress-listen "fd77::1" is not an IPv4 address`: {"--egress-control", "/run/sluice.sock", "--egress-listen", "fd77::1"},
		`--egress-control "" is not an absolute path`:      {"--egress-listen", "10.77.255.1"},
	} {
		_, err := run(t, append([]string{"plugin", "build", t.TempDir(), "--base", "r/b@sha256:" + zeros, "--output", t.TempDir(), "--runtime", "/nonexistent/micad.sock"}, args...)...)
		require.ErrorContains(t, err, want)
	}
}

func TestPluginPush_RefusesAKeyItCannotRead(t *testing.T) {
	_, err := run(t, "plugin", "push", t.TempDir(), "registry.example/plugins/node", "--sign-key", t.TempDir())
	require.Error(t, err)
}

const zeros = "0000000000000000000000000000000000000000000000000000000000000000"
