package runtimeapitest

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// served is the version this package checks, as runtime info names it.
const served = "mvmd.runtime.v1alpha2"

// Version checks that a call to the service of a version the node does not serve, the alpha
// version before v1alpha2, is answered as unimplemented (RA-6).
func Version(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	for _, method := range []string{
		"/mvmd.runtime.v1alpha1.RuntimeService/GetRuntimeInfo",
		"/mvmd.runtime.v1alpha1.RuntimeService/ListMachines",
	} {
		err := cfg.Conn.Invoke(r.ctx(), method, &v1alpha2.GetRuntimeInfoRequest{}, &v1alpha2.GetRuntimeInfoResponse{})
		assert.Equal(t, codes.Unimplemented.String(), status.Code(err).String(), "%s: %v", method, err)
	}
	// Control: the same call of the version served answers.
	r.info()
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Info checks runtime info (RA-87): the version served, a release of at least 1 (RA-9), the one
// Driver in service with its name, version and known capabilities, the kernels with exactly one
// default, and the count of Machines the node holds (RA-92).
func Info(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	info := r.info()
	assert.Contains(t, info.GetApiVersions(), served)
	assert.GreaterOrEqual(t, info.GetRelease(), uint32(1), "a node of release 1 or later; 0 is one built before releases were numbered")

	require.Len(t, info.GetDrivers(), 1, "the one Driver the node's configuration names")
	d := info.GetDrivers()[0]
	assert.NotEmpty(t, d.GetDriver().GetName(), "the Driver's name")
	assert.NotEmpty(t, d.GetDriver().GetVersion(), "the Driver's version")
	for _, c := range d.GetCapabilities() {
		_, known := v1alpha2.Capability_name[int32(c)]
		assert.True(t, known && c != v1alpha2.Capability_CAPABILITY_UNSPECIFIED, "capability %d is a value of this release", c)
	}

	require.NotEmpty(t, info.GetKernels(), "a node that boots the image form offers a kernel")
	defaults := 0
	for _, k := range info.GetKernels() {
		assert.NotEmpty(t, k.GetName())
		assert.Regexp(t, sha256Hex, k.GetDigest(), "kernel %s: the SHA-256 in hex", k.GetName())
		if k.GetIsDefault() {
			defaults++
		}
	}
	assert.Equal(t, 1, defaults, "exactly one kernel is the default")
	assert.True(t, slices.IsSortedFunc(info.GetKernels(), func(a, b *v1alpha2.NodeKernel) int {
		return strings.Compare(a.GetName(), b.GetName())
	}), "the kernels are ordered by name")

	list, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	assert.Equal(t, uint32(len(list.GetMachines())), info.GetCapacity().GetMachines(), "the Machines the node holds")
}
