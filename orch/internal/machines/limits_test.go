package machines_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

func TestLimits_TheCreateCarriesTheSpecsEgressLimitsToTheHost(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	s := spec()
	s.EgressLimits = &machineapi.EgressLimits{BandwidthMbps: 5, Connections: 64}
	r.create("limited", s)
	r.create("plain", spec())
	r.pass()
	creates := r.hosts.Creates("h-a")
	require.Len(t, creates, 2)
	byName := map[string]hostapi.CreateRequest{}
	for _, c := range creates {
		byName[c.Name] = c
	}
	limited, plain := r.record("limited"), r.record("plain")
	assert.Equal(t, &hostapi.EgressLimits{BandwidthMbps: 5, Connections: 64}, byName[limited.Binding.MicroVM(limited.ID)].EgressLimits)
	assert.Nil(t, byName[plain.Binding.MicroVM(plain.ID)].EgressLimits, "control: a spec that asks for none asks the host for none")
}

func TestHostDirectory_AClusterRefusesASpecThatHasOne(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	s := spec()
	s.HostDirectory = &machineapi.HostDirectory{Path: "/srv/share/bot", MountPath: "/workspace"}
	_, _, err := r.svc.Create(t.Context(), "garam", "dir", s)
	var fe *machineapi.FieldError
	require.ErrorAs(t, err, &fe)
	assert.Equal(t, "spec.hostDirectory", fe.Field)
	r.pass()
	assert.Empty(t, r.hosts.Creates("h-a"), "nothing is made")
}
