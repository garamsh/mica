package api

import (
	"net/http"
	"strconv"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// getEgressRecords answers the records of the host's egress gateway after the sequence the query's
// after names, and forgets those up to it, which orch keeps (naru ADR 0104 item 10). A host that
// runs no gateway is 501. The records hold no value and no sealed value.
func (s *Server) getEgressRecords(w http.ResponseWriter, r *http.Request) {
	eg := s.deps.Egress
	if eg == nil {
		writeJSON(w, http.StatusNotImplemented, hostapi.ErrorBody{Error: "this host was started with no --machine-gateway, so it has no egress gateway"})
		return
	}
	after, err := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if err != nil || after < 0 {
		writeJSON(w, http.StatusBadRequest, hostapi.ErrorBody{Error: "the query's after is not a sequence number"})
		return
	}
	id, recs, err := eg.Records(r.URL.Query().Get("id"), after)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, hostapi.ErrorBody{Error: "the host could not keep its egress records: " + err.Error()})
		return
	}
	out := hostapi.EgressRecords{ID: id, Records: make([]hostapi.EgressRecord, 0, len(recs))}
	for _, rec := range recs {
		if e, ok := egressRecord(rec); ok {
			out.Records = append(out.Records, e)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// egressRecord is rec as the host API names it.
func egressRecord(rec egressapi.Record) (hostapi.EgressRecord, bool) {
	switch {
	case rec.SecretUse != nil:
		u := rec.SecretUse
		return hostapi.EgressRecord{Seq: rec.Seq, Type: hostapi.EgressSecretUse, Machine: u.Workspace, Secret: u.Secret.Name,
			Host: u.Host, Minute: u.Minute, Count: u.Count}, true
	case rec.SealFailure != nil:
		f := rec.SealFailure
		return hostapi.EgressRecord{Seq: rec.Seq, Type: hostapi.EgressSealFailure, Machine: f.Workspace, Secret: f.Secret.Name,
			Reason: f.Reason, At: f.At}, true
	case rec.LLMUsage != nil:
		u := rec.LLMUsage
		return hostapi.EgressRecord{Seq: rec.Seq, Type: hostapi.EgressLLMUsage, Machine: u.Workspace, Secret: u.Secret.Name,
			Model: u.Model, Minute: u.Minute, Requests: u.Requests, InputTokens: u.InputTokens, OutputTokens: u.OutputTokens, Refused: u.Refused}, true
	case rec.LLMLimit != nil:
		l := rec.LLMLimit
		return hostapi.EgressRecord{Seq: rec.Seq, Type: hostapi.EgressLLMLimit, Machine: l.Workspace, Secret: l.Secret.Name,
			Model: l.Model, Limit: l.Limit, At: l.At, RetryAfter: l.RetryAfter}, true
	}
	return hostapi.EgressRecord{}, false
}
