package egress_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
)

func use(count int64) egressapi.Record {
	return egressapi.Record{SecretUse: &egressapi.SecretUse{Workspace: "ws-1", Secret: ref, Host: "api.github.com",
		Minute: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), Count: count}}
}

func TestCollect_KeepsEachRecordOnceUnderTheHostsOwnSequenceAcrossARestartOfHostd(t *testing.T) {
	r := start(t)
	r.fake.RestartRecords("e1")
	r.fake.AddRecord(use(1))
	r.fake.AddRecord(use(2))
	require.NoError(t, r.g.Collect(t.Context()))
	require.NoError(t, r.g.Collect(t.Context()), "a collect with nothing new keeps nothing again")
	assert.Zero(t, r.fake.Held(), "the gateway forgets what the host keeps")

	r.g = r.open(t)
	r.fake.AddRecord(use(3))
	require.NoError(t, r.g.Collect(t.Context()))
	_, got, err := r.g.Records("", 0)
	require.NoError(t, err)
	require.Len(t, got, 3, "the file kept the first two across the restart")
	for i, rec := range got {
		assert.EqualValues(t, i+1, rec.Seq)
		assert.EqualValues(t, i+1, rec.SecretUse.Count)
	}
}

func TestCollect_GoesOnNumberingWhenTheGatewayStartsAnotherEpoch(t *testing.T) {
	r := start(t)
	r.fake.RestartRecords("e1")
	r.fake.AddRecord(use(1))
	require.NoError(t, r.g.Collect(t.Context()))
	r.fake.RestartRecords("e2")
	r.fake.AddRecord(use(2))
	require.NoError(t, r.g.Collect(t.Context()))
	_, got, err := r.g.Records("", 0)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.EqualValues(t, 2, got[1].Seq, "the host's numbers do not start again")
	assert.EqualValues(t, 2, got[1].SecretUse.Count)
}

func TestRecords_ForgetsWhatTheReaderKeepsAndGivesTheRestAgain(t *testing.T) {
	r := start(t)
	r.fake.RestartRecords("e1")
	for i := range 3 {
		r.fake.AddRecord(use(int64(i + 1)))
	}
	require.NoError(t, r.g.Collect(t.Context()))
	_, got, _ := r.g.Records("", 1)
	require.Len(t, got, 2)
	_, again, _ := r.g.Records("", 1)
	assert.Equal(t, got, again, "a read repeated after a lost answer returns the same")
	_, rest, _ := r.g.Records("", 3)
	assert.Empty(t, rest)
	r.g = r.open(t)
	_, all, _ := r.g.Records("", 0)
	assert.Empty(t, all, "what the reader kept is forgotten across a restart too")
}
