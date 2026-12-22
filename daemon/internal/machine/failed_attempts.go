package machine

import (
	"cmp"
	"context"
	"log/slog"
	"slices"
)

// DefaultFailedAttemptsKept is how many failed attempts that left no Machine
// the node remembers under their request IDs, unless WithFailedAttemptsKept
// says otherwise (ADR 0164).
const DefaultFailedAttemptsKept = 1024

// forgetFailedAttempts forgets the failed Create Machine and Restore attempts
// past the most the node keeps, the earliest recorded first, so that a client
// that keeps failing under new identifiers does not grow the records without
// bound. A Machine that exists is never touched: its request ID is kept for as
// long as it does. Each identifier is forgotten under its own lock and only
// if it still holds the same failed attempt, so a call that came in for it
// meanwhile keeps what it found. The caller holds no Machine's lock.
//
// A record that cannot be removed from the State Store stays, in memory as on
// disk, and the next failure tries again. Only a Create Machine or Restore that
// failed calls it, since a success records no failed attempt (ADR 0164 item 3):
// the records are counted under s.mu, and gathered and sorted only past the
// most kept.
func (s *service) forgetFailedAttempts(ctx context.Context) {
	type attempt struct {
		id  MachineID
		rec *Record
	}
	// One that left its root disk is kept for the start that removes it.
	isFailed := func(rec *Record) bool {
		return rec.Machine == nil && rec.Request.Failure != nil && !rec.Request.Interrupted
	}
	s.mu.Lock()
	count := 0
	for _, rec := range s.records {
		if isFailed(rec) {
			count++
		}
	}
	if count <= s.failedKept {
		s.mu.Unlock()
		return
	}
	failed := make([]attempt, 0, count)
	for id, rec := range s.records {
		if isFailed(rec) {
			failed = append(failed, attempt{id, rec})
		}
	}
	s.mu.Unlock()
	slices.SortFunc(failed, func(a, b attempt) int {
		if c := a.rec.Request.FailedAt.Compare(b.rec.Request.FailedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	for _, a := range failed[:len(failed)-s.failedKept] {
		s.forgetAttempt(ctx, a.id, a.rec)
	}
}

// forgetAttempt removes the record of one failed attempt if it is still rec.
func (s *service) forgetAttempt(ctx context.Context, id MachineID, rec *Record) {
	defer s.lock(id)()
	if current, ok := s.lookup(id); !ok || current != rec || current.Machine != nil {
		return
	}
	if err := s.store.Remove(ctx, id); err != nil {
		slog.Warn("a failed attempt past the most the node keeps could not be forgotten", "machine", id, "error", err)
		return
	}
	s.mu.Lock()
	delete(s.records, id)
	s.mu.Unlock()
}
