package machine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Watch looks for the end of each Running or Paused Machine's VMM every
// vmmEndPoll, until ctx ends. The supervisor exits with its VMM (ADR 0003), so
// a Machine with no supervisor is one whose VMM has ended or is ending. It also
// starts the Machines Restore marked for a restart once the Start Permitter permits starts, which is when
// the fencing deadline is first armed in the boot (ADR 0062), and it ends the
// VMMs that a call could not (ADR 0226). First it has the guests Restore found
// with shared memory find it again. It returns when all it began has ended.
func (s *service) Watch(ctx context.Context) {
	defer s.restarts.Wait()
	s.findRestored(ctx)
	tick := time.NewTicker(s.vmmEndPoll)
	defer tick.Stop()
	for {
		s.observeEnds(ctx)
		s.restartDue(ctx, false)
		s.endPending(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// restartDue starts each Machine marked for a restart if the Start Permitter
// permits starts, which it does not before the fencing deadline is armed; a
// mark that stands is found again by a later pass. The starts run side by side,
// each under its Machine's lock; wait says whether to return only when they
// have ended.
func (s *service) restartDue(ctx context.Context, wait bool) {
	s.mu.Lock()
	var due []MachineID
	for id, rec := range s.records {
		if m := rec.Machine; m != nil && rec.Unreadable == "" && m.RestartPending && m.RestartOnBoot && (m.State == StateCreated || m.State == StateStopped) {
			due = append(due, id)
		}
	}
	s.mu.Unlock()
	slices.Sort(due)
	var started sync.WaitGroup
	for _, id := range due {
		// Each Machine is asked, since a Machine's own fence may be unarmed
		// while another's start is permitted (ADR 0064).
		if s.permitter.PermitStart(ctx, id) != nil {
			continue
		}
		started.Add(1)
		s.restarts.Add(1)
		go func() {
			defer started.Done()
			defer s.restarts.Done()
			// A refusal or a failure is recorded on the Machine by start.
			_ = s.start(ctx, id, nil, nil, true)
		}()
	}
	if wait {
		started.Wait()
	}
}

// endPending ends the VMM of each Machine marked EndPending, side by side, since
// one that still does not end takes as long as the call that marked it waited.
// A Machine a call or an earlier pass holds is left to it.
func (s *service) endPending(ctx context.Context) {
	s.mu.Lock()
	var pending []MachineID
	for id, rec := range s.records {
		if m := rec.Machine; m != nil && rec.Unreadable == "" && m.EndPending {
			pending = append(pending, id)
		}
	}
	s.mu.Unlock()
	for _, id := range pending {
		unlock, ok := s.tryLock(id)
		if !ok {
			continue
		}
		s.restarts.Go(func() {
			defer unlock()
			s.endLater(ctx, id)
		})
	}
}

// endLater ends the VMM that an earlier call could not and does what that call
// would have done next: the Machine of a failed restore ceases to exist, with
// the failure kept under its request, and any other is Stopped, one that a
// Delete could not end too. While the VMM does not end, the Machine stays
// Faulted with its reason. The caller holds the Machine's lock.
func (s *service) endLater(ctx context.Context, id MachineID) {
	rec, err := s.machine(id)
	if err != nil || !rec.Machine.EndPending {
		return
	}
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	if err := s.supervisor.Terminate(ctx, id); err != nil {
		s.warnUnended(id, err)
		return
	}
	s.mu.Lock()
	delete(s.endWarned, id)
	s.mu.Unlock()
	if asked := rec.Request; asked.Snapshot != "" && asked.Failure != nil {
		asked.FailedAt = s.clock.Now()
		err = s.remove(ctx, id, rec, &asked)
	} else {
		err = s.stopped(ctx, id, rec)
	}
	if err != nil {
		slog.Warn("the VMM of a Faulted Machine has ended, and not all it held is released", "machine", id, "error", err)
		return
	}
	slog.Info("ended the VMM of a Faulted Machine, which a call could not", "machine", id)
}

// unendedEvery is how often the log repeats that a VMM still does not end, which
// each pass of Watch finds anew.
const unendedEvery = 10 * time.Minute

// warnUnended logs that the Machine's VMM still does not end, once per
// unendedEvery.
func (s *service) warnUnended(id MachineID, err error) {
	now := s.monotonic()
	s.mu.Lock()
	last, warned := s.endWarned[id]
	due := !warned || now.Sub(last) >= unendedEvery
	if due {
		s.endWarned[id] = now
	}
	s.mu.Unlock()
	if due {
		slog.Warn("the VMM of a Faulted Machine still does not end; it is tried again", "machine", id, "error", err)
	}
}

// observeEnds settles each Machine recorded as Running or Paused that the
// supervisors no longer list. A listing that fails observes nothing; the next
// one tries again.
func (s *service) observeEnds(ctx context.Context) {
	s.mu.Lock()
	var running []MachineID
	for id, rec := range s.records {
		if m := rec.Machine; m != nil && rec.Unreadable == "" && (m.State == StateRunning || m.State == StatePaused) {
			running = append(running, id)
		}
	}
	orphans := len(s.orphans)
	s.mu.Unlock()
	if len(running) == 0 && orphans == 0 {
		return
	}
	live, err := s.supervisor.Live(ctx)
	if err != nil {
		return
	}
	s.forgetEndedOrphans(live)
	for _, id := range running {
		if !slices.Contains(live, id) {
			// Beside the others: a VMM that outlives its supervisor is waited for.
			s.restarts.Go(func() { s.settleEnd(ctx, id) })
		}
	}
}

// settleEnd moves the Machine to Stopped when its VMM has ended and no call
// holds it, or to Faulted while a VMM outlives its supervisor (vacate). A call
// in progress owns the Machine: whatever the VMM's end does to that call is the
// call's outcome, so a Machine a call holds is left, and found again by a later look. A Machine the fencing deadline no longer
// permits to start is left to the expiry's Expire. The listing that named the Machine is older than
// the lock, so the end is established again once the Machine is held.
func (s *service) settleEnd(ctx context.Context, id MachineID) {
	unlock, ok := s.tryLock(id)
	if !ok {
		return
	}
	defer unlock()
	rec, err := s.machine(id)
	if err != nil {
		return
	}
	m := *rec.Machine
	if m.State != StateRunning && m.State != StatePaused {
		return
	}
	if live, err := s.supervisor.Live(ctx); err != nil || slices.Contains(live, id) {
		return
	}
	// A VMM that ended after the Machine's own fence lapsed was ended by it,
	// and is settled before the permission is asked, which a lapsed fence
	// refuses (ADR 0064).
	if reason, at, lapsed := s.fenceLapse(ctx, m); lapsed {
		ctx, cancel := s.accepted(ctx, 0)
		defer cancel()
		next := m.clone()
		next.FailureReason, next.FenceLapsedAt = reason, at
		s.vacate(ctx, &next, s.supervisor.Terminate(ctx, id))
		if err := s.commit(ctx, rec, next); err != nil {
			s.unrecorded(rec, err)
		}
		return
	}
	// A Machine whose start the fencing deadline refuses is not one the VMM
	// ended: the expiry kills the supervisors, releases its ordering and only
	// then settles the Machines, so the end in that gap is the expiry's, and its
	// Expire settles the Machine (ADR 0033).
	if err := s.permitter.PermitStart(ctx, id); err != nil {
		return
	}
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()

	next := m.clone()
	if s.permitter.EndedByExpiry(id) {
		// A renewal came before the expiry settled the Machine.
		next.FailureReason = reasonExpiryPassed
	} else {
		cause, end := s.endCause(ctx, id)
		next.FailureReason, next.EntrypointEnd = reasonVMMEndedOnItsOwn+": "+cause, end
	}
	s.vacate(ctx, &next, s.supervisor.Terminate(ctx, id))
	if err := s.commit(ctx, rec, next); err != nil {
		s.unrecorded(rec, err)
	}
}

// reasonVMMEndedOnItsOwn begins the reason of a Machine whose VMM ended with no
// call asking it to.
const reasonVMMEndedOnItsOwn = "the VMM ended with no call asking it to"

// endCause says why a VMM that has ended did, from the lines the Guest Agent
// wrote to the console (guest.md §PID 1 duties, "The console lines"), and
// answers the entrypoint's record those lines give, nil when they give none.
// A VMM that ended with no such line is reported as that.
func (s *service) endCause(ctx context.Context, id MachineID) (string, *ExecRecord) {
	record, found, err := s.entrypointFromLog(ctx, id)
	switch {
	case errors.Is(err, ErrConsoleUnavailable):
		return "the Machine has no console log", nil
	case err != nil:
		return fmt.Sprintf("its console log could not be read: %v", err), nil
	case !found:
		return "its console log has no line of the Guest Agent about the entrypoint's end, as when the VMM was killed or crashed", nil
	}
	record.ID = entrypointExec
	switch record.Status {
	case ExecExited:
		if record.TermSignal != 0 {
			return fmt.Sprintf("the entrypoint was ended by signal %d", record.TermSignal), &record
		}
		return fmt.Sprintf("the entrypoint exited with code %d", record.ExitCode), &record
	case ExecNotStarted:
		return "the entrypoint did not start: " + record.Reason, &record
	case ExecCutShort:
		if strings.HasPrefix(record.Reason, "the Guest Agent ended: ") {
			return record.Reason, &record
		}
		return "the entrypoint ended: " + record.Reason, &record
	}
	return "its console log says the entrypoint's end in a form micad does not know", nil
}
