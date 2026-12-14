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
	cursor, err := r.cfg.Store.EgressCursor(ctx, host)
	if err != nil {
		return err
	}
	recs, err := r.cfg.Hosts.EgressRecords(ctx, host, cursor)
	if err != nil || len(recs) == 0 {
		return err
	}
	if first := recs[0].Seq; first > cursor+1 {
		lost := first - cursor - 1
		r.cfg.Log.Warn("a host dropped egress records orch had not read", "host", host, "lost", lost, "after", cursor, "next", first)
		r.fleetEvent(ctx, EventEgressRecordsLost, host, map[string]string{
			"host": host, "lost": strconv.FormatInt(lost, 10), "after": strconv.FormatInt(cursor, 10), "next": strconv.FormatInt(first, 10)})
	}
	now := r.cfg.Clock.Now().UTC()
	for batch := range slices.Chunk(recs, MaxUseBatch) {
		var evs []CallerEvent
		for _, rec := range batch {
			if e := p.byID[rec.Machine]; e != nil {
				if ev, ok := useEvent(rec, e.Record, now); ok {
					evs = append(evs, CallerEvent{Caller: e.Caller, Seq: rec.Seq, Event: ev})
				}
			}
		}
		to := batch[len(batch)-1].Seq
		if err := r.cfg.Store.AppendUse(ctx, host, cursor, to, evs); err != nil {
			if errors.Is(err, ErrRaced) {
				return nil
			}
			return err
		}
		cursor = to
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
