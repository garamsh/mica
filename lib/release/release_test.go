package release

import (
	"cmp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	p, err := Parse("v0.2.1-rc.1+build.5")
	require.NoError(t, err)
	assert.Equal(t, Parsed{Major: 0, Minor: 2, Patch: 1, Pre: "rc.1"}, p)
	p, err = Parse("1.4.0")
	require.NoError(t, err, "a chart's appVersion drops the v")
	assert.Equal(t, "v1.4", p.String())
	for _, bad := range []string{"", "v1.2", "v1.2.x", "v01.2.3", "dev", "v1.2.3.4"} {
		_, err := Parse(bad)
		assert.Error(t, err, bad)
	}
}

// A node agent or shim works with the controller of its release or of the
// next minor, and with no other.
func TestBehind_TheSameOrThePreviousMinor(t *testing.T) {
	for _, lower := range []string{"v0.3.0", "v0.3.7", "v0.2.0", "v0.2.9-rc.1", "0.2.4"} {
		assert.NoError(t, Behind(lower, "v0.3.1"), lower)
	}
	assert.ErrorContains(t, Behind("v0.1.9", "v0.3.0"), "more than one minor release behind")
	assert.ErrorContains(t, Behind("v0.4.0", "v0.3.0"), "ahead of v0.3.0, which is upgraded first")
	assert.ErrorContains(t, Behind("v0.9.0", "v1.0.0"), "more than one minor release behind", "a major apart")
	assert.NoError(t, Behind("", "v0.3.0"), "an unstamped side is not checked")
	assert.NoError(t, Behind("v0.1.0", ""))
	assert.Error(t, Behind("dev", "v0.3.0"), "a stamp that is not a release is refused")
}

// The node agent and the shim of one node may be a minor apart either way.
func TestBeside_OneMinorEitherWay(t *testing.T) {
	assert.NoError(t, Beside("v0.3.0", "v0.2.5"))
	assert.NoError(t, Beside("v0.2.5", "v0.3.0"))
	assert.NoError(t, Beside("v0.3.0", "v0.3.2"))
	assert.ErrorContains(t, Beside("v0.4.0", "v0.2.0"), "more than one minor release apart")
	assert.ErrorContains(t, Beside("v0.2.0", "v0.4.0"), "more than one minor release apart")
	assert.ErrorContains(t, Beside("v1.0.0", "v0.9.0"), "more than one minor release apart")
	assert.NoError(t, Beside("", "v0.4.0"))
}

func TestVersion_EmptyUnlessStamped(t *testing.T) {
	assert.Equal(t, version, Version())
}

// Releases order as semantic versioning does, so v0.1.0-dev.10 is after
// v0.1.0-dev.9 and v0.1.0 after both.
func TestCompare_OrdersAsSemanticVersioning(t *testing.T) {
	order := []string{"v0.1.0-dev.2", "v0.1.0-dev.9", "v0.1.0-dev.10", "v0.1.0-rc.1", "v0.1.0", "v0.1.1", "v0.2.0-dev.1", "v0.2.0", "v1.0.0"}
	for i := range order {
		for j := range order {
			a, err := Parse(order[i])
			require.NoError(t, err)
			b, err := Parse(order[j])
			require.NoError(t, err)
			assert.Equal(t, cmp.Compare(i, j), Compare(a, b), "%s against %s", order[i], order[j])
		}
	}
	a, _ := Parse("0.1.0-dev.6")
	b, _ := Parse("v0.1.0-dev.6")
	assert.Zero(t, Compare(a, b), "the leading v does not count")
}
