package runtimeapifake_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapifake"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapitest"
)

const image = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The fake passes the conformance test with the snapshot and hotplug capabilities, and with none,
// where the scenarios check that the calls those capabilities gate are refused as unsupported.
func TestConformance(t *testing.T) {
	for name, options := range map[string][]runtimeapifake.Option{
		"default":         nil,
		"no capabilities": {runtimeapifake.WithCapabilities()},
	} {
		t.Run(name, func(t *testing.T) {
			fake := runtimeapifake.New(options...)
			fake.Provide(image, 64<<20)
			runtimeapitest.Run(t, runtimeapitest.Config{Conn: fake.Dial(t), ImageDigest: image})
		})
	}
}

// A capability set is reported as given.
func TestWithCapabilities_IsReported(t *testing.T) {
	fake := runtimeapifake.New(runtimeapifake.WithCapabilities(v1alpha2.Capability_CAPABILITY_CONSOLE))
	info, err := fake.GetRuntimeInfo(t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetDrivers(), 1)
	assert.Equal(t, []v1alpha2.Capability{v1alpha2.Capability_CAPABILITY_CONSOLE}, info.GetDrivers()[0].GetCapabilities())
}
