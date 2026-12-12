package main

import (
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/host/internal/api"
	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/network"
)

func TestEgressStopFlags_RefuseAWindowOutOfBoundsAndAZeroMost(t *testing.T) {
	ok := egressStopFlags{window: defaultEgressWindow, mailTries: defaultEgressMailTries, connectionTries: defaultEgressConnectionTries}
	require.NoError(t, ok.check(), "control: the defaults")
	for name, f := range map[string]egressStopFlags{
		"a window under a minute": {window: 59 * time.Second, mailTries: 1, connectionTries: 1},
		"a window over a day":     {window: 25 * time.Hour, mailTries: 1, connectionTries: 1},
		"no mail tries":           {window: time.Minute, connectionTries: 1},
		"no connection tries":     {window: time.Minute, mailTries: 1},
	} {
		assert.Error(t, f.check(), name)
	}
	assert.NoError(t, egressStopFlags{window: time.Minute, mailTries: 1, connectionTries: 1}.check(), "the least of each is taken")
}

func TestEgressMachines_AreTheMicroVMsOnNoNetworkWithTheirOwners(t *testing.T) {
	rt := listed{ms: []mvmd.Machine{
		{ID: "m-a-1", Addresses: []string{"10.0.0.9"}, Annotations: map[string]string{api.OwnerAnnotation: `{"caller":"org-1","machine":"bot"}`}},
		{ID: "plain", Addresses: []string{"10.0.0.10"}},
		{ID: "member", Addresses: []string{"10.0.0.3"}, Annotations: map[string]string{api.OwnerAnnotation: `{"caller":"org-1"}`}},
	}}
	members := func() []network.Member {
		return []network.Member{{Network: "a", Address: netip.MustParseAddr("10.0.0.3")}}
	}
	got, err := egressMachines(rt, members)(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []egresslimit.Machine{
		{Address: netip.MustParseAddr("10.0.0.9"), MicroVM: "m-a-1", Owner: egresslimit.Owner{Caller: "org-1", Machine: "bot"}},
		{Address: netip.MustParseAddr("10.0.0.10"), MicroVM: "plain"},
	}, got, "a network's member is no Machine; one with no owner names none")
}
