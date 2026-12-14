package machines_test

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

var recordMinute = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

// useEvents are the events of garam's log that are not status events.
func (r *rig) useEvents() []machineapi.Event {
	r.t.Helper()
	page, err := r.svc.Events(r.t.Context(), "garam", "")
	require.NoError(r.t, err)
	var out []machineapi.Event
	for _, e := range page.Events {
		if e.Type != machineapi.EventStatus && e.Type != machineapi.EventDeleted {
			out = append(out, e)
		}
	}
	return out
}

func uses(machine string, n int) []hostapi.EgressRecord {
	out := make([]hostapi.EgressRecord, n)
	for i := range out {
		out[i] = hostapi.EgressRecord{Type: hostapi.EgressSecretUse, Machine: machine, Secret: "github", Host: "api.github.com", Minute: recordMinute, Count: int64(i + 1)}
	}
	return out
}

func TestRecords_EachKindIsAnEventOfTheMachinesCallerAndIsAppendedOnce(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	r.hosts.AddEgressRecords("h-a",
		hostapi.EgressRecord{Type: hostapi.EgressSecretUse, Machine: m.ID, Secret: "github", Host: "api.github.com", Minute: recordMinute, Count: 3},
		hostapi.EgressRecord{Type: hostapi.EgressSealFailure, Machine: m.ID, Secret: "oauth", Reason: "the sealed value does not open", At: recordMinute},
		hostapi.EgressRecord{Type: hostapi.EgressLLMUsage, Machine: m.ID, Secret: "claude", Model: "model-a", Minute: recordMinute, Requests: 4, InputTokens: 50, OutputTokens: 60, Refused: 1},
		hostapi.EgressRecord{Type: hostapi.EgressLLMLimit, Machine: m.ID, Secret: "claude", Model: "model-a", Limit: "requestsPerMinute", At: recordMinute, RetryAfter: recordMinute.Add(time.Minute)},
		hostapi.EgressRecord{Type: "from-a-later-release", Machine: m.ID, Secret: "x"},
	)
	r.pass()
	r.pass()

	got := r.useEvents()
	require.Len(t, got, 4, "a record of a type orch does not know is dropped, and each of the others appended once over two passes")
	assert.Equal(t, machineapi.EventSecretUse, got[0].Type)
	assert.Equal(t, "web", got[0].Machine)
	assert.Equal(t, m.ID, got[0].ID)
	assert.Equal(t, "github", got[0].Secret)
	assert.Equal(t, "api.github.com", got[0].Host)
	assert.Equal(t, int64(3), got[0].Count)
	assert.Equal(t, recordMinute, *got[0].Minute)
	assert.Equal(t, machineapi.EventSealFailure, got[1].Type)
	assert.Equal(t, "the sealed value does not open", got[1].Reason)
	assert.Equal(t, machineapi.EventLLMUsage, got[2].Type)
	assert.Equal(t, []int64{4, 50, 60, 1}, []int64{got[2].Requests, got[2].InputTokens, got[2].OutputTokens, got[2].Refused})
	assert.Equal(t, machineapi.EventLLMLimit, got[3].Type)
	assert.Equal(t, "requestsPerMinute", got[3].Limit)
	assert.Equal(t, recordMinute.Add(time.Minute), *got[3].RetryAfter)
	cur, err := r.store.EgressCursor(t.Context(), "h-a")
	require.NoError(t, err)
	assert.EqualValues(t, 5, cur.Seq, "the cursor is past the dropped record too")
	assert.Empty(t, r.fleet.of(machines.EventEgressRecordsLost), "control: no gap")
}

func TestRecords_ANewLeaderOrALostAnswerNeitherDropsNorRepeatsARecord(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	r.hosts.AddEgressRecords("h-a", uses(m.ID, 2)...)
	r.pass()
	require.Len(t, r.useEvents(), 2)

	r.hosts.AddEgressRecords("h-a", uses(m.ID, 1)...)
	r.hosts.Fail("h-a")
	r.pass()
	r.hosts.Recover("h-a")
	require.Len(t, r.useEvents(), 2, "a host that does not answer is read again")

	r.rec = machines.NewReconciler(machines.ReconcilerConfig{Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
	r.pass()
	r.pass()
	assert.Len(t, r.useEvents(), 3, "a new leader reads from the cursor in the store: the third once, the first two not again")
}

func TestRecords_AGapInTheHostsSequenceIsRecordedWithHowManyWereLost(t *testing.T) {
	var logs bytes.Buffer
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet,
		Log: slog.New(slog.NewTextHandler(&logs, nil))})
	r.pass()
	r.hosts.AddEgressRecords("h-a", uses(m.ID, 2)...)
	r.pass()
	r.hosts.AddEgressRecords("h-a", uses(m.ID, 5)...)
	// The host still holds the two read, which it forgets at the next read, and drops them with three more.
	r.hosts.DropEgressRecords("h-a", 5)
	r.pass()
	r.pass()

	lost := r.fleet.of(machines.EventEgressRecordsLost)
	require.Len(t, lost, 1, "once, not on each pass")
	assert.Equal(t, "h-a", lost[0].Subject)
	assert.Equal(t, map[string]string{"host": "h-a", "lost": "3", "after": "2", "next": "6"}, lost[0].Detail)
	assert.Contains(t, logs.String(), "lost=3")
	assert.Len(t, r.useEvents(), 4, "the two before the gap and the two the host kept")
}

func TestRecords_ARecordOfAMachineTheStoreDoesNotHoldIsDroppedAndTheCursorMovesOn(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	r.hosts.AddEgressRecords("h-a", append(uses("0123456789abcdef", 1), uses(m.ID, 1)...)...)
	r.pass()
	assert.Len(t, r.useEvents(), 1)
	cur, err := r.store.EgressCursor(t.Context(), "h-a")
	require.NoError(t, err)
	assert.EqualValues(t, 2, cur.Seq)
}

func TestRecords_AManyRecordsAreAppendedInBatchesTheStoreTakes(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	n := 2*machines.MaxUseBatch + 7
	r.hosts.AddEgressRecords("h-a", uses(m.ID, n)...)
	r.pass()
	got := r.useEvents()
	require.Len(t, got, n)
	for i, e := range got {
		require.Equal(t, int64(i+1), e.Count, "oldest first, in the host's order")
	}
}

func TestRecords_NoEventHoldsASecretsValueOrItsSealedBytes(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	r.putSecrets()
	m := r.create("web", binding())
	r.pass()
	r.hosts.AddEgressRecords("h-a", hostapi.EgressRecord{Type: hostapi.EgressSecretUse, Machine: m.ID, Secret: "github", Host: "api.github.com", Minute: recordMinute, Count: 1},
		hostapi.EgressRecord{Type: hostapi.EgressSealFailure, Machine: m.ID, Secret: "oauth", Reason: "the sealed value does not open", At: recordMinute})
	r.pass()
	got := r.useEvents()
	require.Len(t, got, 2)
	b, err := json.Marshal(got)
	require.NoError(t, err)
	for _, v := range []string{boundValue, clientSecret, refreshValue, unboundValue, otherValue} {
		assert.NotContains(t, string(b), v)
	}
}

func TestRecords_AHostWhoseLedgerWasMadeAnewIsReadFromItsStartAndTheChangeIsRecorded(t *testing.T) {
	r := newRig(t, gatewayHost("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	r.hosts.NewEgressLedger("h-a", "ledger-1")
	r.hosts.AddEgressRecords("h-a", uses(m.ID, 3)...)
	r.pass()
	require.Len(t, r.useEvents(), 3)

	r.hosts.NewEgressLedger("h-a", "ledger-2")
	r.hosts.AddEgressRecords("h-a", uses(m.ID, 1)...)
	r.pass()
	r.pass()

	assert.Len(t, r.useEvents(), 4, "the record numbered 1 is read though the cursor was 3")
	lost := r.fleet.of(machines.EventEgressRecordsLost)
	require.Len(t, lost, 1, "once")
	assert.Equal(t, "ledger-1", lost[0].Detail["was"])
	assert.Equal(t, "ledger-2", lost[0].Detail["now"])
	cur, err := r.store.EgressCursor(t.Context(), "h-a")
	require.NoError(t, err)
	assert.Equal(t, machines.EgressCursor{ID: "ledger-2", Seq: 1}, cur)
}
