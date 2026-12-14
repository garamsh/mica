package gateway

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

func TestRecords_AReadRepeatsUntilTheHostForgetsAndAnotherEpochReadsAll(t *testing.T) {
	r := newRecords()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	u := use{"m-a", egressapi.SecretRef{Caller: "alice", Name: "github"}}
	r.use(u, "a.example", now)
	r.use(u, "b.example", now)
	r.close(now.Add(time.Minute), []egressapi.LLMUsage{{Workspace: "m-a", Model: "m"}})

	all := r.after("", 0)
	require.Len(t, all.Records, 3)
	assert.Equal(t, all, r.after(all.Epoch, 0), "a read repeated after a lost answer returns the same")
	assert.Len(t, r.after(all.Epoch, 1).Records, 2)
	assert.Len(t, r.after("another", 2).Records, 3, "an epoch the gateway does not have reads from the start")

	r.forget("another", 3)
	assert.Len(t, r.after(all.Epoch, 0).Records, 3, "another epoch forgets none")
	r.forget(all.Epoch, 2)
	left := r.after(all.Epoch, 0)
	require.Len(t, left.Records, 1)
	assert.EqualValues(t, 3, left.Records[0].Seq, "numbers are not reused")
	assert.NotNil(t, left.Records[0].LLMUsage)
}

func TestRecords_AreBoundedAndForgetTheOldestFirst(t *testing.T) {
	r := newRecords()
	for range maxRecords + 5 {
		r.add(egressapi.Record{LLMLimit: &egressapi.LLMLimit{}})
	}
	all := r.after("", 0)
	assert.Len(t, all.Records, maxRecordsAnswer, "one read answers a bounded count")
	assert.EqualValues(t, 6, all.Records[0].Seq)
	assert.Len(t, r.held, maxRecords)
}

func TestRecords_ASealThatDoesNotOpenIsRecordedOncePerTableThatLacksIt(t *testing.T) {
	r := newRecords()
	now := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	k := sealKey{use{"m-a", egressapi.SecretRef{Caller: "alice", Name: "github"}}}
	r.seals(now, map[sealKey]string{k: "the sealed value does not open"})
	r.seals(now, map[sealKey]string{k: "the sealed value does not open"})
	require.Len(t, r.after("", 0).Records, 1, "the same table again adds none")
	r.seals(now, nil)
	r.seals(now, map[sealKey]string{k: "the sealed value does not open"})
	got := r.after("", 0).Records
	require.Len(t, got, 2, "a seal that opened and fails again is recorded again")
	assert.Equal(t, "the sealed value does not open", got[1].SealFailure.Reason)
	assert.Equal(t, "m-a", got[1].SealFailure.Workspace)
}
