package machineapitest

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// EgressLimits checks a spec's egress limits (spec release 8, MA-56): a create keeps them and a read
// answers them as asked, a value above the server's most among them; a repeat with the same limits
// is the same spec, and with others a conflict; a field above MaxEgressLimit is 422 invalid naming
// it, and makes no Machine. That the server holds the Machine to them is the implementation's to
// test.
func EgressLimits(t *testing.T, c Config) {
	c = c.check(t)
	ctx := t.Context()
	spec := c.Spec
	spec.EgressLimits = &machineapi.EgressLimits{BandwidthMbps: 5, Connections: machineapi.MaxEgressLimit}
	name := unique("limits")
	m := create(t, c.Caller, name, spec)
	read, err := c.Caller.Machine(ctx, name)
	require.NoError(t, err)
	for what, x := range map[string]machineapi.Spec{"create": m.Spec, "read": read.Spec} {
		assert.Equal(t, spec.EgressLimits, x.EgressLimits, "%s keeps the limits as asked", what)
	}
	_, created, err := c.Caller.CreateMachine(ctx, name, spec)
	require.NoError(t, err)
	assert.False(t, created, "the same limits again are the same spec")
	other := spec
	other.EgressLimits = &machineapi.EgressLimits{BandwidthMbps: 10}
	_, _, err = c.Caller.CreateMachine(ctx, name, other)
	refused(t, err, http.StatusConflict, machineapi.CodeConflict, "other limits under the same name")

	for field, limits := range map[string]machineapi.EgressLimits{
		"spec.egressLimits.bandwidthMbps": {BandwidthMbps: machineapi.MaxEgressLimit + 1},
		"spec.egressLimits.connections":   {Connections: machineapi.MaxEgressLimit + 1},
	} {
		bad, n := c.Spec, unique("limits-bad")
		bad.EgressLimits = &limits
		t.Cleanup(func() { _ = c.Caller.DeleteMachine(context.Background(), n) })
		_, _, err := c.Caller.CreateMachine(ctx, n, bad)
		refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, field)
		var e *machineapi.Error
		if assert.ErrorAs(t, err, &e) {
			assert.Contains(t, e.Message, field, "the refusal names the field")
		}
		_, err = c.Caller.Machine(ctx, n)
		refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "the refused create made nothing")
	}
}
