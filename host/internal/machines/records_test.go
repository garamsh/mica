package machines

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// heldRecords is hostd's egress component as takeRecords sees it: the records the gateway made, of
// which a read forgets those up to the sequence it names.
type heldRecords struct {
	records []egressapi.Record
	id      string
}

func (h *heldRecords) SetSecrets(context.Context, []egressapi.Secret) error { return nil }
func (h *heldRecords) Keys(context.Context) ([]egressapi.Key, error)        { return nil, nil }

func (h *heldRecords) Records(id string, after int64) (string, []egressapi.Record, error) {
	if id != "" && id != h.id {
		after = 0
	}
	h.records = slices.DeleteFunc(h.records, func(r egressapi.Record) bool { return r.Seq <= after })
	if h.id == "" {
		h.id = "ledger-1"
	}
	return h.id, slices.Clone(h.records), nil
}

func (h *heldRecords) add(seq int64, r egressapi.Record) {
	r.Seq = seq
	h.records = append(h.records, r)
}

var recordsMinute = time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

func useRecord(machine string, count int64) egressapi.Record {
	return egressapi.Record{SecretUse: &egressapi.SecretUse{Workspace: machine, Secret: egressapi.SecretRef{Caller: "garam", Name: "github"},
		Host: "api.github.com", Minute: recordsMinute, Count: count}}
}

// recordsServer is a single-host Machine API over the records file in dir that holds the Machine web of
// garam.
func recordsServer(t *testing.T, dir string, eg Egress, logs *bytes.Buffer) *Server {
	t.Helper()
	s, err := New(Options{File: filepath.Join(dir, "machines.json"), Egress: eg, Log: slog.New(slog.NewTextHandler(logs, nil)),
		Now: func() time.Time { return recordsMinute.Add(time.Hour) }})
	require.NoError(t, err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec.Machines["garam/web"] == nil {
		s.rec.Machines["garam/web"] = &machine{Caller: "garam", Name: "web", ID: "0123456789abcdef", Status: machineapi.Status{Phase: machineapi.PhaseRunning}}
		s.emit(machineapi.EventStatus, s.rec.Machines["garam/web"])
		require.NoError(t, s.save())
	}
	return s
}

func eventsOf(t *testing.T, s *Server, types ...machineapi.EventType) []machineapi.Event {
	t.Helper()
	p, err := s.events("garam", "")
	require.NoError(t, err)
	var out []machineapi.Event
	for _, e := range p.Events {
		if slices.Contains(types, e.Type) {
			out = append(out, e)
		}
	}
	return out
}

func TestTakeRecords_AppendsEachKindOnceAndAfterARestartToo(t *testing.T) {
	dir := t.TempDir()
	logs := &bytes.Buffer{}
	eg := &heldRecords{}
	s := recordsServer(t, dir, eg, logs)
	eg.add(1, useRecord("0123456789abcdef", 3))
	eg.add(2, egressapi.Record{SealFailure: &egressapi.SealFailure{Workspace: "0123456789abcdef", Secret: egressapi.SecretRef{Caller: "garam", Name: "oauth"}, Reason: "does not open", At: recordsMinute}})
	eg.add(3, egressapi.Record{LLMUsage: &egressapi.LLMUsage{Workspace: "0123456789abcdef", Secret: egressapi.SecretRef{Caller: "garam", Name: "claude"}, Model: "model-a", Minute: recordsMinute, Requests: 2, InputTokens: 5, OutputTokens: 6, Refused: 1}})
	eg.add(4, egressapi.Record{LLMLimit: &egressapi.LLMLimit{Workspace: "0123456789abcdef", Secret: egressapi.SecretRef{Caller: "garam", Name: "claude"}, Model: "model-a", Limit: "requestsPerMinute", At: recordsMinute, RetryAfter: recordsMinute.Add(time.Minute)}})
	eg.add(5, useRecord("ffffffffffffffff", 9))
	require.NoError(t, s.takeRecords())
	require.NoError(t, s.takeRecords())

	got := eventsOf(t, s, machineapi.EventSecretUse, machineapi.EventSealFailure, machineapi.EventLLMUsage, machineapi.EventLLMLimit)
	require.Len(t, got, 4, "a record of a Machine the file does not hold is dropped, the rest appended once")
	assert.Equal(t, machineapi.EventSecretUse, got[0].Type)
	assert.Equal(t, "web", got[0].Machine)
	assert.Equal(t, []any{"github", "api.github.com", int64(3), recordsMinute}, []any{got[0].Secret, got[0].Host, got[0].Count, *got[0].Minute})
	assert.Equal(t, "does not open", got[1].Reason)
	assert.Equal(t, []int64{2, 5, 6, 1}, []int64{got[2].Requests, got[2].InputTokens, got[2].OutputTokens, got[2].Refused})
	assert.Equal(t, recordsMinute.Add(time.Minute), *got[3].RetryAfter)

	s = recordsServer(t, dir, eg, logs)
	eg.add(6, useRecord("0123456789abcdef", 4))
	require.NoError(t, s.takeRecords())
	assert.Len(t, eventsOf(t, s, machineapi.EventSecretUse), 2, "after a restart the cursor in the file keeps the first from being appended again")
}

func TestTakeRecords_LogsHowManyRecordsTheHostDroppedBeforeTheyWereRead(t *testing.T) {
	dir := t.TempDir()
	logs := &bytes.Buffer{}
	eg := &heldRecords{}
	s := recordsServer(t, dir, eg, logs)
	eg.add(1, useRecord("0123456789abcdef", 1))
	require.NoError(t, s.takeRecords())
	assert.NotContains(t, logs.String(), "dropped", "control: no gap")
	eg.add(5, useRecord("0123456789abcdef", 5))
	require.NoError(t, s.takeRecords())
	assert.Contains(t, logs.String(), "lost=3")
	assert.Len(t, eventsOf(t, s, machineapi.EventSecretUse), 2)
}

func TestTakeRecords_UseEventsBeyondTheirBoundDropTheOldestUseEventsAndNoStatusEvent(t *testing.T) {
	dir := t.TempDir()
	eg := &heldRecords{}
	s := recordsServer(t, dir, eg, &bytes.Buffer{})
	p, err := s.events("garam", "")
	require.NoError(t, err)
	cursor := p.Cursor
	n := useLogSize + 3
	for i := range n {
		eg.add(int64(i+1), useRecord("0123456789abcdef", int64(i+1)))
	}
	require.NoError(t, s.takeRecords())

	assert.Len(t, eventsOf(t, s, machineapi.EventStatus), 1, "the status event stays")
	got := eventsOf(t, s, machineapi.EventSecretUse)
	require.Len(t, got, useLogSize)
	assert.EqualValues(t, 4, got[0].Count, "the oldest three went")
	_, err = s.events("garam", cursor)
	assert.Error(t, err, "a cursor before the dropped events is expired")
}

func TestTakeRecords_ALedgerMadeAnewIsReadFromItsStart(t *testing.T) {
	dir := t.TempDir()
	logs := &bytes.Buffer{}
	eg := &heldRecords{}
	s := recordsServer(t, dir, eg, logs)
	eg.add(1, useRecord("0123456789abcdef", 1))
	eg.add(2, useRecord("0123456789abcdef", 2))
	eg.add(3, useRecord("0123456789abcdef", 3))
	require.NoError(t, s.takeRecords())

	eg.records, eg.id = nil, "ledger-2"
	eg.add(1, useRecord("0123456789abcdef", 4))
	require.NoError(t, s.takeRecords())
	assert.Len(t, eventsOf(t, s, machineapi.EventSecretUse), 4, "the record numbered 1 is read though the cursor was 3")
	assert.Contains(t, logs.String(), "ledger-2")
	require.NoError(t, s.takeRecords())
	assert.Len(t, eventsOf(t, s, machineapi.EventSecretUse), 4)
}
