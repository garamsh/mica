package machineapitest

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// HostDirectory checks a spec's host directory (spec release 9, MA-57): a form the library's rules
// refuse is 422 invalid naming the field, and so is a well-formed one at a server that allows none,
// which neither implementation in this repository is set to do in its scenarios; neither makes a
// Machine. What a server set to allow a directory keeps and guards is the implementation's to test.
func HostDirectory(t *testing.T, c Config) {
	c = c.check(t)
	ctx := t.Context()
	for field, d := range map[string]machineapi.HostDirectory{
		"spec.hostDirectory.path":      {Path: "srv/share", MountPath: "/data"},
		"spec.hostDirectory.mountPath": {Path: "/srv/share", MountPath: "data"},
	} {
		t.Run(field, func(t *testing.T) {
			bad, n := c.Spec, unique("hostdir-bad")
			bad.HostDirectory = &d
			t.Cleanup(func() { _ = c.Caller.DeleteMachine(t.Context(), n) })
			_, _, err := c.Caller.CreateMachine(ctx, n, bad)
			refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, field)
			var e *machineapi.Error
			if assert.ErrorAs(t, err, &e) {
				assert.Contains(t, e.Message, field, "the refusal names the field")
			}
		})
	}
	spec, n := c.Spec, unique("hostdir")
	spec.HostDirectory = &machineapi.HostDirectory{Path: "/srv/share/bot", MountPath: "/workspace"}
	_, _, err := c.Caller.CreateMachine(ctx, n, spec)
	refused(t, err, http.StatusUnprocessableEntity, machineapi.CodeInvalid, "a server that allows no host directory")
	var e *machineapi.Error
	if assert.ErrorAs(t, err, &e) {
		assert.Contains(t, e.Message, "spec.hostDirectory", "the refusal names the field")
	}
	_, err = c.Caller.Machine(ctx, n)
	refused(t, err, http.StatusNotFound, machineapi.CodeNotFound, "the refused create made nothing")
	require.Error(t, err)
}
