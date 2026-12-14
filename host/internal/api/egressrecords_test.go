package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
)

func TestEgressRecord_NamesEachKindForTheMachineAndTheSecretAndHoldsNoValue(t *testing.T) {
	ref := egressapi.SecretRef{Caller: "alice", Name: "github"}
	at := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		rec  egressapi.Record
		want hostapi.EgressRecord
	}{
		{egressapi.Record{Seq: 1, SecretUse: &egressapi.SecretUse{Workspace: "m-1", Secret: ref, Host: "api.github.com", Minute: at, Count: 4}},
			hostapi.EgressRecord{Seq: 1, Type: hostapi.EgressSecretUse, Machine: "m-1", Secret: "github", Host: "api.github.com", Minute: at, Count: 4}},
		{egressapi.Record{Seq: 2, SealFailure: &egressapi.SealFailure{Workspace: "m-1", Secret: ref, Reason: "does not open", At: at}},
			hostapi.EgressRecord{Seq: 2, Type: hostapi.EgressSealFailure, Machine: "m-1", Secret: "github", Reason: "does not open", At: at}},
		{egressapi.Record{Seq: 3, LLMUsage: &egressapi.LLMUsage{Workspace: "m-1", Secret: ref, Model: "m", Minute: at, Requests: 2, InputTokens: 3, OutputTokens: 4, Refused: 1}},
			hostapi.EgressRecord{Seq: 3, Type: hostapi.EgressLLMUsage, Machine: "m-1", Secret: "github", Model: "m", Minute: at, Requests: 2, InputTokens: 3, OutputTokens: 4, Refused: 1}},
		{egressapi.Record{Seq: 4, LLMLimit: &egressapi.LLMLimit{Workspace: "m-1", Secret: ref, Model: "m", Limit: egressapi.LimitTokensPerDay, At: at, RetryAfter: at.Add(time.Hour)}},
			hostapi.EgressRecord{Seq: 4, Type: hostapi.EgressLLMLimit, Machine: "m-1", Secret: "github", Model: "m", Limit: egressapi.LimitTokensPerDay, At: at, RetryAfter: at.Add(time.Hour)}},
	}
	for _, tt := range tests {
		got, ok := egressRecord(tt.rec)
		require.True(t, ok)
		assert.Equal(t, tt.want, got)
	}
	_, ok := egressRecord(egressapi.Record{Seq: 5})
	assert.False(t, ok, "a record of a kind this host does not know is left out")
	raw, _ := json.Marshal(tests[0].want)
	assert.NotContains(t, string(raw), "sealed")
}
