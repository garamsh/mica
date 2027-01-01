package hostnet_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Replace changes what the Machine's tap passes to what the new policy allows,
// in both families, and leaves the tap and its addresses (ADR 0163).
func TestReplace_TheTapPassesWhatTheNewPolicyAllowsAndNothingElse(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		g := l.start("m", ingressOn(5000))
		require.True(t, g.admits(t, outside4, 5000), "the setup: the first policy admits 5000")
		require.False(t, g.admits(t, outside4, 5001), "the setup: and not 5001")

		require.NoError(t, l.net.Replace(context.Background(), "m", ingressOn(5001)))

		assert.True(t, g.admits(t, outside4, 5001), "IPv4: the new policy's port")
		assert.False(t, g.admits(t, outside4, 5000), "IPv4: the old policy's port")
		assert.True(t, g.admits(t, outside6, 5001), "IPv6: the new policy's port")
		assert.False(t, g.admits(t, outside6, 5000), "IPv6: the old policy's port")

		// A repeat is the same rules again.
		require.NoError(t, l.net.Replace(context.Background(), "m", ingressOn(5001)))
		assert.True(t, g.admits(t, outside4, 5001), "after a repeat")
	})
}

// A Machine whose network was withdrawn, or that holds none, has no tap to
// replace the policy at, and the call says so.
func TestReplace_AMachineWithNoTapIsAnError(t *testing.T) {
	inNamespace(t, func(t *testing.T) {
		l := newLab(t, dualStack())
		l.start("m", ingressOn(5000))
		require.NoError(t, l.net.Withdraw(context.Background(), "m"))

		assert.ErrorContains(t, l.net.Replace(context.Background(), "m", ingressOn(5001)), "no policy chain")
		assert.ErrorContains(t, l.net.Replace(context.Background(), "nobody", ingressOn(5001)), "holds no network identity")
	})
}
