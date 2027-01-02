package runtimeapitest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// NetworkPolicy checks Set network policy (RA-163, RA-164, release 3): a Created, a Running and a
// Stopped Machine each take a new policy, which Inspect and List then report, the state left as
// it was; the policy in effect and a repeat succeed and change nothing; an empty policy is
// taken as closed; an invalid policy and one with an egress rule (RA-213, release 27) are
// rejected and an absent Machine is not found, each changing nothing; and a repeat of the
// creating call still matches what it asked, so it succeeds.
func NetworkPolicy(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(3), "Set network policy is release 3")
	r.arm()
	id := r.name("rat-policy")
	r.create(id)

	dns := &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{
		Prefix: "192.0.2.53/32", Protocol: v1alpha2.Protocol_PROTOCOL_UDP, Ports: []*v1alpha2.PortRange{{First: 53, Last: 53}},
	}}}
	web := &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{
		{Prefix: "198.51.100.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP, Ports: []*v1alpha2.PortRange{{First: 443, Last: 443}}},
		{Prefix: "2001:db8::/32", Protocol: v1alpha2.Protocol_PROTOCOL_ANY},
	}}
	set := func(policy *v1alpha2.NetworkPolicy, state v1alpha2.MachineState, when string) {
		t.Helper()
		resp, err := r.c.SetNetworkPolicy(r.ctx(), &v1alpha2.SetNetworkPolicyRequest{MachineId: id, Policy: policy})
		require.NoError(t, err, "set the policy %s", when)
		want := policy
		if want == nil {
			want = &v1alpha2.NetworkPolicy{}
		}
		assert.True(t, proto.Equal(want, resp.GetMachine().GetNetworkPolicy()), "the answer reports the policy %s: %v", when, resp.GetMachine().GetNetworkPolicy())
		got := r.inspect(id)
		assert.True(t, proto.Equal(want, got.GetNetworkPolicy()), "Inspect reports the policy %s: %v", when, got.GetNetworkPolicy())
		assert.Equal(t, state.String(), got.GetState().String(), "the state is left as it was %s", when)
	}

	set(dns, v1alpha2.MachineState_MACHINE_STATE_CREATED, "while Created")
	set(dns, v1alpha2.MachineState_MACHINE_STATE_CREATED, "again, the policy in effect")

	r.start(id)
	set(web, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "while Running")
	listed, err := r.c.ListMachines(r.ctx(), &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	found := false
	for _, m := range listed.GetMachines() {
		if m.GetId() == id {
			found = true
			assert.True(t, proto.Equal(web, m.GetNetworkPolicy()), "List reports the policy: %v", m.GetNetworkPolicy())
		}
	}
	assert.True(t, found, "List reports the Machine")

	_, err = r.c.SetNetworkPolicy(r.ctx(), &v1alpha2.SetNetworkPolicyRequest{MachineId: id, Policy: &v1alpha2.NetworkPolicy{
		Ingress: []*v1alpha2.NetworkRule{{Prefix: "192.0.2.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_ICMP, Ports: []*v1alpha2.PortRange{{First: 1, Last: 1}}}},
	}})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "set a policy with ports on an ICMP rule")
	assert.True(t, proto.Equal(web, r.inspect(id).GetNetworkPolicy()), "the refusal changed nothing")

	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(27), "an egress rule is refused from release 27")
	out := &v1alpha2.NetworkPolicy{Egress: []*v1alpha2.NetworkRule{{Prefix: "192.0.2.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP}}, Ingress: web.GetIngress()}
	_, err = r.c.SetNetworkPolicy(r.ctx(), &v1alpha2.SetNetworkPolicyRequest{MachineId: id, Policy: out})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "set a policy with an egress rule")
	assert.ErrorContains(t, err, "egress", "the refusal names the field")
	opens := r.request(r.name("rat-policy-egress"))
	opens.NetworkPolicy = out
	_, err = r.c.CreateMachine(r.ctx(), opens)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create a Machine with an egress rule")
	assert.True(t, proto.Equal(web, r.inspect(id).GetNetworkPolicy()), "the refusal changed nothing")

	_, err = r.c.SetNetworkPolicy(r.ctx(), &v1alpha2.SetNetworkPolicyRequest{MachineId: r.name("rat-policy-absent"), Policy: web})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "set the policy of an absent Machine")

	r.stop(id)
	set(nil, v1alpha2.MachineState_MACHINE_STATE_STOPPED, "while Stopped, empty")

	again, err := r.c.CreateMachine(r.ctx(), r.request(id))
	require.NoError(t, err, "a repeat of the creating call is compared with what it asked, not the policy set since")
	assert.True(t, proto.Equal(&v1alpha2.NetworkPolicy{}, again.GetMachine().GetNetworkPolicy()), "and reports the policy in effect: %v", again.GetMachine().GetNetworkPolicy())
}

// RestorePolicy checks that a snapshot carries no network policy (RA-85): the restored Machine is
// under the policy its Restore names, an empty one where it names none, and, on a node that gives
// Machines addresses, has an address of its own.
func RestorePolicy(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	if !r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		return // Snapshots checks the refusal.
	}
	origin := r.name("conf-snap-pol-src")
	req := r.request(origin)
	req.NetworkPolicy = &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{Prefix: "192.0.2.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_TCP}}}
	_, err := r.c.CreateMachine(r.ctx(), req)
	require.NoError(t, err, "create %s under a policy", origin)
	t.Cleanup(func() { r.remove(origin) })
	running := r.start(origin)
	snap := r.name("conf-snap-pol")
	_, err = r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{SnapshotId: snap, RequestId: "req-" + snap, MachineId: origin})
	require.NoError(t, err, "snapshot")
	t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })

	named := &v1alpha2.NetworkPolicy{Ingress: []*v1alpha2.NetworkRule{{Prefix: "198.51.100.0/24", Protocol: v1alpha2.Protocol_PROTOCOL_UDP, Ports: []*v1alpha2.PortRange{{First: 53, Last: 53}}}}}
	for _, tc := range []struct {
		name   string
		policy *v1alpha2.NetworkPolicy
	}{{"another policy", named}, {"no policy", nil}} {
		restored := r.name("conf-snap-pol-dst")
		_, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap, NetworkPolicy: tc.policy})
		require.NoError(t, err, "restore under %s", tc.name)
		got := r.inspect(restored)
		assert.Equal(t, describePolicy(tc.policy), describePolicy(got.GetNetworkPolicy()), "a restore under %s is under it, not the origin's", tc.name)
		for _, a := range got.GetAddresses() {
			assert.NotContains(t, running.GetAddresses(), a, "a restored Machine has a new address")
		}
		r.remove(restored)
	}
}

// describePolicy renders a policy's rules, an absent policy as an empty one.
func describePolicy(p *v1alpha2.NetworkPolicy) string {
	var b strings.Builder
	for _, rule := range p.GetIngress() {
		b.WriteString(rule.GetPrefix() + " " + rule.GetProtocol().String())
		for _, ports := range rule.GetPorts() {
			fmt.Fprintf(&b, " %d-%d", ports.GetFirst(), ports.GetLast())
		}
		b.WriteString("\n")
	}
	return b.String()
}
