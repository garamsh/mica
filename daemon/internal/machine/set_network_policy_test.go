package machine_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// widened is the base spec's policy with one more egress rule, so it differs
// from what a Machine is created with.
func widened() machine.NetworkPolicy {
	p := baseSpec().Policy
	p.Ingress = append(p.Ingress, machine.NetworkRule{Prefix: netip.MustParsePrefix("192.0.2.0/24"), Protocol: machine.ProtocolUDP, Ports: []machine.PortRange{{First: 53, Last: 53}}})
	return p
}

// A Running or Paused Machine's tap takes the new policy, and the record
// reports it.
func TestSetNetworkPolicy_ATappedMachinesTapTakesItAndTheRecordReportsIt(t *testing.T) {
	for _, state := range []machine.State{machine.StateRunning, machine.StatePaused} {
		t.Run(state.String(), func(t *testing.T) {
			e := newEnv()
			e.inState(t, "m", state)

			require.NoError(t, e.svc.SetNetworkPolicy(context.Background(), "m", widened()))

			applied, ok := e.net.Applied("m")
			require.True(t, ok)
			assert.Equal(t, widened(), applied, "the tap enforces the new policy")
			assert.Equal(t, widened(), e.requireState(t, "m", state).Policy, "the state is unchanged and the record holds the policy")
			assert.Equal(t, 1, e.net.Calls("replace"))
			rec, ok := e.store.Record("m")
			require.True(t, ok)
			assert.Equal(t, widened(), rec.Machine.Policy, "recorded durably")
			assert.Equal(t, baseSpec().Policy, rec.Request.Spec.Policy, "the creating request is unchanged, so its repeat still matches")
		})
	}
}

// A Created or Stopped Machine has no tap: the record takes the policy and the
// next start applies it.
func TestSetNetworkPolicy_AMachineWithNoTapTakesItAtItsNextStart(t *testing.T) {
	for _, state := range []machine.State{machine.StateCreated, machine.StateStopped} {
		t.Run(state.String(), func(t *testing.T) {
			e := newEnv()
			e.inState(t, "m", state)

			require.NoError(t, e.svc.SetNetworkPolicy(context.Background(), "m", widened()))
			assert.Zero(t, e.net.Calls("replace"), "no tap to change")
			assert.Equal(t, widened(), e.requireState(t, "m", state).Policy)

			require.NoError(t, e.svc.Start(context.Background(), "m"))
			applied, ok := e.net.Applied("m")
			require.True(t, ok)
			assert.Equal(t, widened(), applied, "the start applied the new policy")
		})
	}
}

// The call names a target state: the policy in effect changes nothing, and a
// repeat is safe.
func TestSetNetworkPolicy_ThePolicyInEffectChangesNothing(t *testing.T) {
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	ctx := context.Background()

	require.NoError(t, e.svc.SetNetworkPolicy(ctx, "m", baseSpec().Policy))
	assert.Zero(t, e.net.Calls("replace"))

	require.NoError(t, e.svc.SetNetworkPolicy(ctx, "m", widened()))
	require.NoError(t, e.svc.SetNetworkPolicy(ctx, "m", widened()), "a repeat")
	assert.Equal(t, 1, e.net.Calls("replace"), "the repeat changed nothing")
}

// An empty policy is a policy like any other: closed.
func TestSetNetworkPolicy_EmptyClosesTheMachine(t *testing.T) {
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)

	require.NoError(t, e.svc.SetNetworkPolicy(context.Background(), "m", machine.NetworkPolicy{}))
	applied, ok := e.net.Applied("m")
	require.True(t, ok)
	assert.Empty(t, applied.Ingress)
	assert.Empty(t, applied.Ingress)
}

// The refusals change nothing: an invalid policy, a Faulted Machine and one
// that does not exist.
func TestSetNetworkPolicy_RefusalsChangeNothing(t *testing.T) {
	ctx := context.Background()
	t.Run("an invalid policy is rejected", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		bad := machine.NetworkPolicy{Ingress: []machine.NetworkRule{{Prefix: netip.MustParsePrefix("10.0.0.0/8"), Protocol: machine.ProtocolICMP, Ports: []machine.PortRange{{First: 1, Last: 1}}}}}
		requireKind(t, e.svc.SetNetworkPolicy(ctx, "m", bad), machine.ErrInvalid)
		assert.Equal(t, baseSpec().Policy, e.requireState(t, "m", machine.StateRunning).Policy)
		assert.Zero(t, e.net.Calls("replace"))
	})
	t.Run("a Faulted Machine is a failed precondition", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateFaulted)
		requireKind(t, e.svc.SetNetworkPolicy(ctx, "m", widened()), machine.ErrPreconditionFailed)
		assert.Equal(t, baseSpec().Policy, e.requireState(t, "m", machine.StateFaulted).Policy)
	})
	t.Run("an absent Machine is not found", func(t *testing.T) {
		e := newEnv()
		requireKind(t, e.svc.SetNetworkPolicy(ctx, "nobody", widened()), machine.ErrNotFound)
	})
}

// A tap that cannot take the policy fails the call and leaves the one in
// effect, at the tap and in the record.
func TestSetNetworkPolicy_ATapThatCannotTakeItLeavesThePolicyInEffect(t *testing.T) {
	e := newEnv()
	e.inState(t, "m", machine.StateRunning)
	e.net.FailAt("replace", errBoom)

	requireKind(t, e.svc.SetNetworkPolicy(context.Background(), "m", widened()), machine.ErrFailed)
	applied, _ := e.net.Applied("m")
	assert.Equal(t, baseSpec().Policy, applied)
	assert.Equal(t, baseSpec().Policy, e.requireState(t, "m", machine.StateRunning).Policy)
}

// A record that cannot be written puts the old policy back at the tap; a tap
// that cannot take it back leaves the Machine Faulted, since what it enforces
// is then unknown.
func TestSetNetworkPolicy_ARecordThatCannotBeWrittenPutsTheOldPolicyBack(t *testing.T) {
	t.Run("put back", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		e.store.FailAt("save", errBoom)

		requireKind(t, e.svc.SetNetworkPolicy(context.Background(), "m", widened()), machine.ErrFailed)
		applied, _ := e.net.Applied("m")
		assert.Equal(t, baseSpec().Policy, applied, "the tap enforces the old policy again")
		assert.Equal(t, baseSpec().Policy, e.requireState(t, "m", machine.StateRunning).Policy)
		assert.Equal(t, 2, e.net.Calls("replace"))
	})
	t.Run("not put back", func(t *testing.T) {
		e := newEnv()
		e.inState(t, "m", machine.StateRunning)
		e.store.FailAt("save", errBoom)
		e.net.FailAfter("replace", 1, errBoom)

		requireKind(t, e.svc.SetNetworkPolicy(context.Background(), "m", widened()), machine.ErrFailed)
		m := e.requireState(t, "m", machine.StateFaulted)
		assert.Contains(t, m.FailureReason, "could not be put back")

		// Control: a Faulted Machine still stops.
		e.store.Heal("save")
		require.NoError(t, e.svc.Stop(context.Background(), "m", time.Second))
	})
}
