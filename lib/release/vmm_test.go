package release

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A program answers for the release it was built for and for no other.
func TestShippedVMMs_AnswersOnlyForThisProgramsRelease(t *testing.T) {
	was := version
	t.Cleanup(func() { version = was })

	version = "v0.2.0"
	for _, tag := range []string{"v0.2.0", "0.2.0"} {
		vmms, err := ShippedVMMs(tag)
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"firecracker": FirecrackerVersion, "cloud-hypervisor": CloudHypervisorVersion}, vmms)
	}
	_, err := ShippedVMMs("v0.2.1")
	require.ErrorContains(t, err, "is of v0.2.0")

	version = ""
	_, err = ShippedVMMs("v0.2.0")
	require.ErrorContains(t, err, "checkout")
}

// The VMMs a release packs are the ones its fetch scripts pin, so a pin moved
// without the version here would have upgrade-check compare another VMM.
func TestVMMVersions_AreThePinnedOnes(t *testing.T) {
	for _, c := range []struct{ script, pin, version string }{
		{"../../tooling/firecracker/fetch.sh", "FIRECRACKER_VERSION", FirecrackerVersion},
		{"../../tooling/cloud-hypervisor/fetch.sh", "CLOUD_HYPERVISOR_VERSION", CloudHypervisorVersion},
	} {
		script, err := os.ReadFile(c.script)
		require.NoError(t, err)
		pin := regexp.MustCompile(`(?m)^` + c.pin + `=v(\S+)$`).FindSubmatch(script)
		require.NotNil(t, pin, "%s pins %s", c.script, c.pin)
		assert.Equal(t, string(pin[1]), c.version, c.script)
	}
}

func TestNodeVMMs_ReadsBackWhatItWrote(t *testing.T) {
	n := NodeVMMs{Release: "v0.2.0", Handlers: map[string]VMM{"mica-light": {Name: "firecracker", Version: "1.17.0"}}}
	assert.JSONEq(t, `{"release":"v0.2.0","handlers":{"mica-light":{"name":"firecracker","version":"1.17.0"}}}`, n.String())
	got, err := ParseNodeVMMs(n.String())
	require.NoError(t, err)
	assert.Equal(t, n, got)

	_, err = ParseNodeVMMs("firecracker")
	require.ErrorContains(t, err, AnnotationNodeVMMs)
}
