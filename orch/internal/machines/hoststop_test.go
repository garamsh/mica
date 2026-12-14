package machines_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

func TestHostStop_AMachineItsHostStoppedForItsEgressStaysStoppedUntilItsCallerStartsIt(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	vm := "m-" + m.ID + "-1"
	assert.Equal(t, &hostapi.Owner{Caller: "garam", Machine: "web"}, r.hosts.Creates("h-a")[0].Owner, "the create names the Machine's owner to the host")

	r.hosts.HostStop("h-a", vm, hostapi.HostStop{Reason: hostapi.StopEgressLimit, Detail: "the Machine sent 51 packets to a mail port in 10m0s, more than the host's 50", At: time.Now()})
	r.pass()
	rec := r.record("web")
	assert.Equal(t, "stopped", r.hosts.MicroVMs("h-a")[vm].State, "the Machine is not started again")
	assert.Equal(t, machineapi.StateStopped, rec.Spec.State, "its desired state is stopped")
	assert.Equal(t, machineapi.PhaseStopped, rec.Status.Phase)
	assert.Equal(t, machineapi.StopEgressLimit, rec.Status.StopReason)
	assert.Contains(t, rec.Status.Reason, "51 packets to a mail port")
	assert.Equal(t, rec.Status.Generation, rec.Status.ObservedGeneration)
	assert.Empty(t, r.fleet.of(machines.EventRestart), "a host's stop is no restart")
	stops := r.fleet.of(machines.EventStopped)
	require.Len(t, stops, 1, "the fleet's log has the stop")
	assert.Equal(t, "egress-limit", stops[0].Detail["reason"])
	assert.Equal(t, vm, stops[0].Detail["microvm"])
	page, err := r.svc.Events(t.Context(), "garam", "")
	require.NoError(t, err)
	last := page.Events[len(page.Events)-1]
	assert.Equal(t, machineapi.EventStatus, last.Type)
	assert.Equal(t, machineapi.StopEgressLimit, last.Status.StopReason, "the caller reads the stop in a status event")

	r.clock.Advance(machines.RestartEvery + time.Second)
	r.pass()
	assert.Equal(t, "stopped", r.hosts.MicroVMs("h-a")[vm].State, "a later pass does not start it either")
	assert.Equal(t, machineapi.StopEgressLimit, r.record("web").Status.StopReason, "and keeps the reason")
	assert.Contains(t, r.record("web").Status.Reason, "51 packets to a mail port", "and the host's words")
	assert.Len(t, r.fleet.of(machines.EventStopped), 1, "the stop is recorded once")

	_, err = r.svc.Start(t.Context(), "garam", "web")
	require.NoError(t, err)
	assert.Empty(t, r.record("web").Status.StopReason, "a start clears the reason")
	r.pass()
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")[vm].State, "the caller's start runs it")
	assert.Equal(t, machineapi.PhaseRunning, r.record("web").Status.Phase)
	assert.Empty(t, r.record("web").Status.Reason)
}

func TestHostStop_AStopOnItsOwnWithNoHostStopIsRestartedAsBefore(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	vm := "m-" + m.ID + "-1"
	r.hosts.Exit("h-a", vm, "stopped")
	r.pass()
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")[vm].State, "control: a microVM the host did not stop is started again")
	assert.Empty(t, r.record("web").Status.StopReason)
}
