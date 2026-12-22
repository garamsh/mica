package runtimeapitest

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// Deadline checks the node's fencing deadline on a node whose deadline has never been armed: a
// Start is refused until the first renewal arms it (RA-155), a length that is not positive is
// refused and changes nothing (RA-151), a renewal applies only above the last renewal number
// (RA-147, RA-152), and inspect reports the length, the time left and the last number (RA-148).
// It leaves the deadline armed for six hours.
func Deadline(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	inspect := func() *v1alpha2.DeadlineStatus {
		t.Helper()
		resp, err := r.c.InspectDeadline(r.ctx(), &v1alpha2.InspectDeadlineRequest{})
		require.NoError(t, err, "inspect the deadline")
		return resp.GetStatus()
	}
	renew := func(length time.Duration, number uint64) (*v1alpha2.DeadlineStatus, error) {
		resp, err := r.c.RenewDeadline(r.ctx(), &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(length), RenewalNumber: number})
		return resp.GetStatus(), err
	}

	require.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED.String(), inspect().GetPhase().String(),
		"Deadline needs a node whose deadline was never armed")

	id := r.name("rat-deadline")
	r.create(id)
	_, err := r.c.StartMachine(r.ctx(), &v1alpha2.StartMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start with the deadline not armed")
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_CREATED, "a refused start")

	for _, length := range []time.Duration{0, -time.Second} {
		_, err = renew(length, 1)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a renewal of length "+length.String())
	}
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_NOT_ARMED.String(), inspect().GetPhase().String(), "a refused renewal arms nothing")

	got, err := renew(time.Hour, 5)
	require.NoError(t, err, "the first renewal")
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED.String(), got.GetPhase().String(), "the first renewal arms it")
	assert.Equal(t, uint64(5), got.GetLastRenewalNumber())
	assert.Equal(t, time.Hour, got.GetLength().AsDuration())
	assert.LessOrEqual(t, got.GetRemaining().AsDuration(), time.Hour, "the time left is counted from receipt")

	for _, number := range []uint64{5, 4} {
		got, err = renew(2*time.Hour, number)
		require.NoError(t, err, "a renewal numbered %d, not above the last", number)
		assert.Equal(t, uint64(5), got.GetLastRenewalNumber(), "renewal %d changes nothing", number)
		assert.Equal(t, time.Hour, got.GetLength().AsDuration(), "renewal %d changes nothing", number)
		assert.LessOrEqual(t, got.GetRemaining().AsDuration(), time.Hour, "renewal %d extends nothing", number)
	}

	got, err = renew(armedFor, 6)
	require.NoError(t, err, "a renewal above the last")
	assert.Equal(t, uint64(6), got.GetLastRenewalNumber())
	assert.Equal(t, armedFor, got.GetLength().AsDuration(), "a longer length is accepted")
	assert.Greater(t, got.GetRemaining().AsDuration(), time.Hour, "the new length counts from this renewal")

	now := inspect()
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED.String(), now.GetPhase().String())
	assert.Equal(t, uint64(6), now.GetLastRenewalNumber())
	assert.Equal(t, armedFor, now.GetLength().AsDuration())

	r.start(id)
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_RUNNING, "a start once armed")
}

// DeadlineLength checks that a length longer than the node can count is taken and keeps the
// deadline armed (RA-168): renewed for a thousand years, the deadline is armed with more than two
// hundred years remaining, and a later renewal brings it back to armedFor. It leaves the deadline
// armed for armedFor.
func DeadlineLength(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	got, err := r.c.InspectDeadline(r.ctx(), &v1alpha2.InspectDeadlineRequest{})
	require.NoError(t, err)
	number := got.GetStatus().GetLastRenewalNumber()

	const year = 365 * 24 * time.Hour
	long, err := r.c.RenewDeadline(r.ctx(), &v1alpha2.RenewDeadlineRequest{
		Length: &durationpb.Duration{Seconds: 1000 * int64(year/time.Second)}, RenewalNumber: number + 1,
	})
	require.NoError(t, err, "renew for a thousand years")
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED.String(), long.GetStatus().GetPhase().String(), "armed, not wrapped to an expiry already passed")
	assert.Greater(t, long.GetStatus().GetRemaining().AsDuration(), 200*year, "the furthest expiry the node can count")

	back, err := r.c.RenewDeadline(r.ctx(), &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(armedFor), RenewalNumber: number + 2})
	require.NoError(t, err, "renew for a shorter length")
	assert.LessOrEqual(t, back.GetStatus().GetRemaining().AsDuration(), armedFor, "a shorter length is taken")
}
