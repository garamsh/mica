package machines

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// readRecords reads, from each host that answers and runs an egress gateway, the records its hostd
// keeps after the cursor orch holds for it, and appends them to the callers' logs as use events,
// moving the cursor in the transaction that appends them (naru ADR 0104 item 10, naru ADR 0117). A
// host that does not answer is read again by the next pass, from the same cursor.
func (r *Reconciler) readRecords(ctx context.Context, p *pass) []error {
	var hosts []string
	for _, id := range slices.Sorted(maps.Keys(p.hosts)) {
		if h := p.hosts[id]; h.Answering && h.Gateway && !h.Abandoned {
			hosts = append(hosts, id)
		}
	}
	errs := make([]error, len(hosts))
	var wg sync.WaitGroup
	for i, h := range hosts {
		wg.Go(func() {
			if err := r.readHostRecords(ctx, p, h); err != nil {
				errs[i] = fmt.Errorf("read the egress records of %s: %w", h, err)
			}
		})
	}
	wg.Wait()
	return errs
}

func (r *Reconciler) readHostRecords(ctx context.Context, p *pass, host string) error {
	stored, err := r.cfg.Store.EgressCursor(ctx, host)
	if err != nil {
		return err
	}
	cursor := stored
	ans, err := r.cfg.Hosts.EgressRecords(ctx, host, cursor.ID, cursor.Seq)
	if err != nil {
		return err
	}
	if cursor.ID != "" && ans.ID != cursor.ID {
		// The host's file was lost and its ledger made anew, which numbers from 1: what orch read of
		// the old one says nothing of this one, and the host answered from the start. What the old one still
		// held when its file was lost is unknown (naru ADR 0117 item 4).
		r.cfg.Log.Warn("a host's egress ledger is another than the one orch read", "host", host, "was", cursor.ID, "now", ans.ID)
		r.fleetEvent(ctx, EventEgressRecordsLost, host, map[string]string{
			"host": host, "reason": "the host's egress ledger changed", "was": cursor.ID, "now": ans.ID, "after": strconv.FormatInt(cursor.Seq, 10)})
		cursor = EgressCursor{ID: ans.ID}
	} else if cursor.ID == "" {
		cursor.ID = ans.ID
	}
	recs := ans.Records
	if len(recs) == 0 {
		if cursor == stored {
			return nil
		}
		return r.appendUse(ctx, host, stored, cursor, nil)
	}
	if first := recs[0].Seq; first > cursor.Seq+1 {
		lost := first - cursor.Seq - 1
		r.cfg.Log.Warn("a host dropped egress records orch had not read", "host", host, "lost", lost, "after", cursor.Seq, "next", first)
		r.fleetEvent(ctx, EventEgressRecordsLost, host, map[string]string{
			"host": host, "lost": strconv.FormatInt(lost, 10), "after": strconv.FormatInt(cursor.Seq, 10), "next": strconv.FormatInt(first, 10)})
	}
	now := r.cfg.Clock.Now().UTC()
	from := stored
	for batch := range slices.Chunk(recs, MaxUseBatch) {
		var evs []CallerEvent
		for _, rec := range batch {
			if e := p.byID[rec.Machine]; e != nil {
				if ev, ok := useEvent(rec, e.Record, now); ok {
					evs = append(evs, CallerEvent{Caller: e.Caller, Seq: rec.Seq, Event: ev})
				}
			}
		}
		to := EgressCursor{ID: cursor.ID, Seq: batch[len(batch)-1].Seq}
		if err := r.appendUse(ctx, host, from, to, evs); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// appendUse appends evs and moves the host's cursor; a cursor another writer moved since it was
// read is no failure, since the next pass reads from the one in the store.
func (r *Reconciler) appendUse(ctx context.Context, host string, from, to EgressCursor, evs []CallerEvent) error {
	if err := r.cfg.Store.AppendUse(ctx, host, from, to, evs); err != nil && !errors.Is(err, ErrRaced) {
		return err
	}
	return nil
}

// useEvent is the record as the event of the Machine's caller's log, false for a type it does not
// know. The event holds what the record holds, never a value.
func useEvent(rec hostapi.EgressRecord, m Record, at time.Time) (machineapi.Event, bool) {
	ev := machineapi.Event{Machine: m.Name, ID: m.ID, Status: m.Status, Time: at, Secret: rec.Secret}
	minute := func() *time.Time { return &rec.Minute }
	switch rec.Type {
	case hostapi.EgressSecretUse:
		ev.Type, ev.Host, ev.Minute, ev.Count = machineapi.EventSecretUse, rec.Host, minute(), rec.Count
	case hostapi.EgressSealFailure:
		ev.Type, ev.Reason, ev.At = machineapi.EventSealFailure, rec.Reason, &rec.At
	case hostapi.EgressLLMUsage:
		ev.Type, ev.Model, ev.Minute = machineapi.EventLLMUsage, rec.Model, minute()
		ev.Requests, ev.InputTokens, ev.OutputTokens, ev.Refused = rec.Requests, rec.InputTokens, rec.OutputTokens, rec.Refused
	case hostapi.EgressLLMLimit:
		ev.Type, ev.Model, ev.Limit, ev.At = machineapi.EventLLMLimit, rec.Model, rec.Limit, &rec.At
		if !rec.RetryAfter.IsZero() {
			ev.RetryAfter = &rec.RetryAfter
		}
	default:
		return machineapi.Event{}, false
	}
	return ev, true
}
