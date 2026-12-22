package runtimeapitest

import (
	"errors"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// Events checks the event stream (RA-90, RA-98 to RA-100): each committed state change of a
// Machine and its deletion are emitted with a sequence number that grows; a stream resumed after
// a sequence gives the same events after it, with no gap or repeat; and a sequence ahead of what
// the node has emitted is answered with "resync required", which ends the stream.
func Events(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	r.arm()
	id := r.name("rat-events")
	r.create(id)

	live, err := r.c.WatchEvents(r.ctx(), &v1alpha2.WatchEventsRequest{})
	require.NoError(t, err, "watch from the oldest event held")
	var last uint64
	read := func(stream v1alpha2.RuntimeService_WatchEventsClient, until func(*v1alpha2.WatchEventsResponse) bool) []*v1alpha2.WatchEventsResponse {
		t.Helper()
		var got []*v1alpha2.WatchEventsResponse
		for {
			ev, err := stream.Recv()
			require.NoError(t, err, "read the stream until the event awaited")
			require.Nil(t, ev.GetResyncRequired(), "a stream from a sequence the node holds is not cut")
			if len(got) > 0 {
				require.Greater(t, ev.GetSequence(), got[len(got)-1].GetSequence(), "the sequence grows")
			}
			got = append(got, ev)
			if until(ev) {
				return got
			}
		}
	}
	reached := func(state v1alpha2.MachineState) func(*v1alpha2.WatchEventsResponse) bool {
		return func(ev *v1alpha2.WatchEventsResponse) bool {
			return ev.GetMachineId() == id && ev.GetStateChanged() != nil && ev.GetStateChanged().GetState() == state
		}
	}
	deleted := func(ev *v1alpha2.WatchEventsResponse) bool {
		return ev.GetMachineId() == id && ev.GetMachineDeleted() != nil
	}

	held := read(live, reached(v1alpha2.MachineState_MACHINE_STATE_CREATED))
	from := held[len(held)-1].GetSequence()

	r.start(id)
	after := read(live, reached(v1alpha2.MachineState_MACHINE_STATE_RUNNING))
	r.stop(id)
	after = append(after, read(live, reached(v1alpha2.MachineState_MACHINE_STATE_STOPPED))...)
	_, err = r.c.DeleteMachine(r.ctx(), &v1alpha2.DeleteMachineRequest{MachineId: id})
	require.NoError(t, err)
	after = append(after, read(live, deleted)...)
	require.Greater(t, after[0].GetSequence(), from, "the live events follow the held ones")
	last = after[len(after)-1].GetSequence()

	resumed, err := r.c.WatchEvents(r.ctx(), &v1alpha2.WatchEventsRequest{AfterSequence: from})
	require.NoError(t, err, "watch after a sequence")
	again := read(resumed, deleted)
	require.Len(t, again, len(after), "a resumed stream gives the events after the sequence, no more and no fewer")
	for i := range after {
		assert.True(t, proto.Equal(after[i], again[i]), "event %d after %d: live %v, resumed %v", i, from, after[i], again[i])
	}

	ahead, err := r.c.WatchEvents(r.ctx(), &v1alpha2.WatchEventsRequest{AfterSequence: last + 1_000_000})
	require.NoError(t, err, "watch after a sequence the node has not emitted")
	ev, err := ahead.Recv()
	require.NoError(t, err, "the answer to a sequence ahead")
	assert.NotNil(t, ev.GetResyncRequired(), "resync required, not %v", ev)
	_, err = ahead.Recv()
	assert.True(t, errors.Is(err, io.EOF), "the stream ends after resync required: %v", err)
}

// EventRetention checks the retention runtime info states (RA-165, release 3): it is at least
// one, and a stream from the oldest event held starts no later than the retention allows, so a
// stream resumed after any of the latest event_retention sequences is served without "resync
// required".
func EventRetention(t *testing.T, cfg Config) {
	r := begin(t, cfg)
	info := r.info()
	require.GreaterOrEqual(t, info.GetRelease(), uint32(3), "event_retention is release 3")
	retention := uint64(info.GetEventRetention())
	require.NotZero(t, retention, "a node of release 3 states its retention")
	r.arm()
	id := r.name("rat-retention")
	r.create(id)

	oldest, err := r.c.WatchEvents(r.ctx(), &v1alpha2.WatchEventsRequest{})
	require.NoError(t, err, "watch from the oldest event held")
	var first, latest uint64
	for {
		ev, err := oldest.Recv()
		require.NoError(t, err, "read until the Machine's creation")
		require.Nil(t, ev.GetResyncRequired(), "a stream from the oldest event held is not cut")
		if first == 0 {
			first = ev.GetSequence()
		}
		if ev.GetMachineId() == id && ev.GetStateChanged().GetState() == v1alpha2.MachineState_MACHINE_STATE_CREATED {
			latest = ev.GetSequence()
			break
		}
	}
	floor := uint64(1)
	if latest > retention {
		floor = latest - retention + 1
	}
	assert.LessOrEqual(t, first, floor, "the node holds at least the latest %d of the %d events it emitted", retention, latest)

	resumed, err := r.c.WatchEvents(r.ctx(), &v1alpha2.WatchEventsRequest{AfterSequence: floor - 1})
	require.NoError(t, err, "watch after the oldest sequence the retention covers")
	ev, err := resumed.Recv()
	require.NoError(t, err)
	assert.Nil(t, ev.GetResyncRequired(), "a sequence within the retention is served")
	assert.Equal(t, floor, ev.GetSequence(), "from the event after it")
}
