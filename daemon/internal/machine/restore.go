package machine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"
)

const (
	// reasonVMMEnded begins the reason of a Machine found without a supervisor.
	reasonVMMEnded = "the VMM ended while micad was not running"
	// reasonNetworkLost is the reason of a Machine whose network the node no
	// longer holds.
	reasonNetworkLost = "the Machine's network could not be restored after micad restarted"
)

// Restore rebuilds the lifecycle from the State Store after a restart: the
// records, the request-ID memory, the exec entries and the disk-holder index. It then checks each
// Machine recorded as Running or Paused against the live supervisors. It runs
// once, before any other call.
//
// A VMM runs in its supervisor's PID namespace, which dies with its init
// (ADR 0003), so the VMM of a Machine with no live supervisor has ended or is
// ending: the Machine becomes Stopped with the reason, and its network is
// withdrawn, once the VMM is gone, and is Faulted where it is not in time. A
// Machine whose supervisor lives keeps its recorded state. If the supervisors cannot be
// listed, the Machines that claim to run are Faulted, since micad cannot
// establish their state; so is a Machine whose record cannot be decoded. A
// live supervisor that no Running or Paused record claims is terminated: its
// Start never reported success. The
// Driver's own list of VMMs confirms a Machine in the Driver issues.
//
// A disk a Running Machine's record lists is checked against the VMM and the
// guest, since the call that recorded it may have died before either had it
// (ADR 0023): reconcileDisks.
//
// It is refused, before anything is changed, where a Machine has shared memory
// and the node none.
//
// It waits for VMMs to end no longer than endBy, all of them together.
func (s *service) Restore(ctx context.Context, endBy time.Time) error {
	records, err := s.store.Load(ctx)
	if err != nil {
		return fmt.Errorf("load the records: %w", err)
	}
	if err := s.requireSharedMemoryOf(records); err != nil {
		return err
	}
	s.mu.Lock()
	for i := range records {
		rec := records[i]
		if rec.Unreadable != "" {
			// Held in memory only: the stored bytes stay as they are.
			rec.Machine = &Machine{
				ID:            rec.ID,
				State:         StateFaulted,
				FailureReason: "the Machine's record could not be read: " + rec.Unreadable,
			}
		}
		s.execs.load(rec.Execs)
		rec.Execs = nil // the entries are held in the ledger
		s.records[rec.ID] = &rec
		if m := rec.Machine; m != nil && rec.Unreadable == "" {
			if m.RootDisk != "" {
				s.held[m.RootDisk] = m.ID
			}
			for _, a := range m.Disks {
				s.held[a.Disk] = m.ID
			}
		}
	}
	// Rebuild the allocator from every restored record so that a restarted daemon
	// does not hand out a UID still in use (ADR 0015).
	for i := range records {
		rec := records[i]
		if rec.Unreadable != "" || rec.Machine == nil {
			continue
		}
		if err := s.uids.restoreMachine(rec.ID, rec.Machine.User.UID); err != nil {
			s.mu.Unlock()
			return err
		}
	}
	s.mu.Unlock()

	live := map[MachineID]bool{}
	ids, liveErr := s.supervisor.Live(ctx)
	for _, id := range ids {
		live[id] = true
	}
	// One bound for all, so that VMMs that do not end hold the start up once.
	ending, cancel := context.WithDeadline(ctx, endBy)
	defer cancel()
	s.endAtStart(ending, live, liveErr == nil)
	for _, rec := range records {
		m := rec.Machine
		if rec.Unreadable != "" || m == nil {
			continue
		}
		stored, _ := s.lookup(rec.ID)
		switch {
		case m.State == StateRunning || m.State == StatePaused:
			switch {
			case liveErr != nil:
				err = s.faultRestored(ctx, stored, "the supervisors could not be listed: %v", liveErr)
			case !live[rec.ID]:
				// Only a Running Machine is restarted: a Paused one was asked to pause.
				if reason, at, lapsed := s.fenceLapse(ctx, *m); lapsed {
					err = s.settleLapsed(ctx, stored, reason, at, s.supervisor.Terminate(ending, rec.ID))
					break
				}
				cause, end := s.endCause(ctx, rec.ID)
				err = s.settleRestored(ctx, stored, reasonVMMEnded+": "+cause, end, m.State == StateRunning && s.bootChanged(*m), s.supervisor.Terminate(ending, rec.ID))
			}
		case m.StartedInBoot != "" && (m.State == StateCreated || m.State == StateStopped):
			var ended error
			if !live[rec.ID] {
				// A live supervisor is ended below, with the others no record claims.
				ended = s.supervisor.Terminate(ending, rec.ID)
			}
			err = s.settleInterruptedStart(ctx, stored, ended)
		}
		if err != nil {
			return err
		}
	}

	// A supervisor no Running or Paused record claims was started by a call
	// that never reported success, or belongs to a Machine whose record is
	// gone: nothing promised it, and no call could reach it.
	var errs []error
	for _, id := range ids {
		stored, recorded := s.lookup(id)
		if recorded && stored.Unreadable == "" && stored.Machine != nil && (stored.Machine.State == StateRunning || stored.Machine.State == StatePaused) {
			continue
		}
		if recorded && stored.Unreadable != "" {
			// Its state is unknown and it is Faulted; Delete ends its VMM.
			continue
		}
		if !recorded {
			// No record holds it: nothing promised it and nothing can say it is
			// not wanted, so it is left running and reported (ADR 0071).
			s.markOrphan(id)
			continue
		}
		if stored.interrupted() {
			continue // Ended below.
		}
		if err := s.endUnclaimed(ctx, ending, id, stored, recorded); err != nil {
			errs = append(errs, err)
		}
	}
	s.settleInterruptedRestores(ctx, ending)
	s.refollowProbes()
	return errors.Join(append(errs, s.sweepState(ctx, ending), s.sweepSharedMemory(), s.reconcileDisks(ctx), s.reconcileOwners(ctx), s.reconcileNetwork(ctx))...)
}

// endAtStart kills the VMMs the start is to end, side by side, and waits for
// them until ending ends: after a wait for one that is stuck there is no time
// left to see another end. What each has come to is asked again by the step that
// settles its Machine. Where the supervisors were not listed, a Running or
// Paused Machine is Faulted and its VMM left.
func (s *service) endAtStart(ending context.Context, live map[MachineID]bool, listed bool) {
	s.mu.Lock()
	var ids []MachineID
	for id, rec := range s.records {
		m := rec.Machine
		switch {
		case rec.interrupted():
			ids = append(ids, id)
		case rec.Unreadable != "" || m == nil && !live[id]:
		case m != nil && (m.State == StateRunning || m.State == StatePaused):
			if listed && !live[id] {
				ids = append(ids, id)
			}
		case live[id] || m.StartedInBoot != "":
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	var ends sync.WaitGroup
	for _, id := range ids {
		ends.Go(func() { _ = s.supervisor.Terminate(ending, id) })
	}
	ends.Wait()
}

// markOrphan records a live supervisor no record holds and reports it.
func (s *service) markOrphan(id MachineID) {
	s.mu.Lock()
	if s.orphans == nil {
		s.orphans = make(map[MachineID]bool)
	}
	s.orphans[id] = true
	s.mu.Unlock()
	s.events.Orphaned(id)
}

// refuseOrphan is the refusal of a call that would make a Machine of an
// identifier an orphan holds: a record of it would claim a supervisor that no
// call started, and the next start would end it (ADR 0071). An orphan whose
// supervisor has ended since is forgotten, and the call goes on.
func (s *service) refuseOrphan(ctx context.Context, id MachineID) error {
	if !s.isOrphan(id) {
		return nil
	}
	if live, err := s.supervisor.Live(ctx); err == nil {
		s.forgetEndedOrphans(live)
		if !s.isOrphan(id) {
			return nil
		}
	}
	return fail(ErrPreconditionFailed, "a supervisor of %q runs with no record of it, an orphan the node left running at its start: end it on the host, or wait for its fencing expiry, before a Machine of this identifier is made", id)
}

func (s *service) isOrphan(id MachineID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.orphans[id]
}

// Orphans implements Service.
func (s *service) Orphans(context.Context) []MachineID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.orphans))
}

// forgetEndedOrphans drops the orphans no supervisor lists any more: a
// supervisor ends with its VMM.
func (s *service) forgetEndedOrphans(live []MachineID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.orphans {
		if !slices.Contains(live, id) {
			delete(s.orphans, id)
		}
	}
}

// sweepState removes the state kept for each Machine the State Store does not
// hold, so that no state outlives the Machine it belonged to. A supervisor
// that still lives was ended above; one that cannot be ended is reported.
// State the supervision did not attempt to remove, which a cgroup of the
// Machine's that the host still holds keeps, is logged and left for the next
// start, so a stuck cgroup does not stop the daemon from starting.
func (s *service) sweepState(ctx, ending context.Context) error {
	ids, err := s.supervisor.ListState(ctx)
	if err != nil {
		return fmt.Errorf("list the state kept on the host: %w", err)
	}
	var errs []error
	for _, id := range ids {
		// The record of a failed attempt holds no Machine.
		// A restore that is still marked may have a VMM that could not be ended.
		if rec, recorded := s.lookup(id); recorded && (rec.Machine != nil || rec.interrupted()) || s.isOrphan(id) {
			continue
		}
		err := s.supervisor.RemoveState(ending, id)
		switch {
		case errors.Is(err, ErrNotAttempted):
			// Nothing was removed, so the next start's sweep tries again.
			slog.Warn("the state of an unrecorded Machine is kept for the next start", "machine", id, "error", err)
		case err != nil:
			errs = append(errs, fmt.Errorf("remove the state of unrecorded Machine %q: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// reconcileDisks brings each Running Machine's record of its disks into
// agreement with its VMM and its guest, or Faults the Machine with a reason
// naming the disk. A disk the VMM has no drive for was never attached, or was
// unplugged before the record caught up, so the record drops it. A drive added
// since boot is found by the guest again, which is repeatable. Nothing is
// unplugged: the guest may be using the disk, and only its release makes that
// safe. A Driver without disk hot-plug has had no disk added to a running VMM.
// The Machines are settled side by side.
func (s *service) reconcileDisks(ctx context.Context) error {
	if !s.driver.Info().has(CapabilityDiskHotplug) {
		return nil
	}
	s.mu.Lock()
	var running []*Record
	for _, rec := range s.records {
		if m := rec.Machine; m != nil && rec.Unreadable == "" && m.State == StateRunning {
			running = append(running, rec)
		}
	}
	s.mu.Unlock()

	errs := make([]error, len(running))
	var settling sync.WaitGroup
	for i, rec := range running {
		settling.Go(func() { errs[i] = s.settleDisks(ctx, rec) })
	}
	settling.Wait()
	return errors.Join(errs...)
}

// settleAnswer is how long the guest of one Machine may take to find all its
// disks and layers again when micad starts. It is longer than an attach's for
// one, since the Machine of a guest that does not meet it is Faulted.
const settleAnswer = 2 * time.Minute

// settleDisks is reconcileDisks for one Machine, whose guest has settleAnswer
// for all of its questions.
func (s *service) settleDisks(ctx context.Context, rec *Record) error {
	asking, cancel := context.WithTimeout(ctx, s.settleAnswer)
	defer cancel()
	var errs []error
	for _, a := range slices.Clone(rec.Machine.Disks) {
		if rec.Machine.State != StateRunning {
			break
		}
		if err := s.settleDisk(ctx, asking, rec, a); err != nil {
			errs = append(errs, err)
		}
	}
	for _, l := range slices.Clone(rec.Machine.Layers) {
		if rec.Machine.State != StateRunning {
			break
		}
		if err := s.settleLayer(ctx, asking, rec, l.Digest); err != nil {
			errs = append(errs, err)
		}
	}
	if rec.Machine.State == StateRunning {
		if err := s.settleSharedMemory(ctx, rec); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// settleDisk checks one disk of a Running Machine's record against its VMM and
// its guest, which is asked on asking.
func (s *service) settleDisk(ctx, asking context.Context, rec *Record, att DiskAttachment) error {
	disk := att.Disk
	state, err := s.driver.Drive(ctx, rec.ID, disk)
	if err != nil {
		return s.faultRestored(ctx, rec, "disk %q: the drives of the VMM could not be read after micad restarted: %v", disk, err)
	}
	switch state {
	case DriveHotPlugged:
		if err := s.guest.FindDisk(asking, rec.ID, att); err != nil {
			return s.faultRestored(ctx, rec, "disk %q is on the VMM and the guest could not find it after micad restarted: %v", disk, err)
		}
	case DriveAbsent:
		next := rec.Machine.clone()
		next.Disks = slices.DeleteFunc(next.Disks, func(a DiskAttachment) bool { return a.Disk == disk })
		err := s.commit(ctx, rec, next)
		if err != nil {
			// The record could not be updated: hold the finding in memory.
			s.setMachine(rec, &next)
		}
		var recorded error
		if err != nil {
			recorded = fmt.Errorf("record the restored disks of %q: %w", rec.ID, err)
		}
		return errors.Join(recorded, s.giveBack(ctx, disk))
	}
	return nil
}

// settleLayer checks one layer of a Running Machine's record against its VMM
// and its guest, as settleDisk does a disk (ADR 0180 item 5): a layer the VMM
// has no drive for is dropped from the record, a hot-plugged one is found by
// the guest again.
func (s *service) settleLayer(ctx, asking context.Context, rec *Record, digest string) error {
	disk := layerDisk(digest)
	state, err := s.driver.Drive(ctx, rec.ID, disk)
	if err != nil {
		return s.faultRestored(ctx, rec, "layer %s: the drives of the VMM could not be read after micad restarted: %v", digest, err)
	}
	switch state {
	case DriveHotPlugged:
		if err := s.guest.FindDisk(asking, rec.ID, layerAttachment(digest)); err != nil {
			return s.faultRestored(ctx, rec, "layer %s is on the VMM and the guest could not find it after micad restarted: %v", digest, err)
		}
	case DriveAbsent:
		next := rec.Machine.clone()
		next.Layers = slices.DeleteFunc(next.Layers, func(l Layer) bool { return l.Digest == digest })
		if err := s.commit(ctx, rec, next); err != nil {
			s.setMachine(rec, &next)
			return fmt.Errorf("record the restored layers of %q: %w", rec.ID, err)
		}
	}
	return nil
}

// reconcileOwners gives each disk a record lists to its Machine again, so a
// disk file is owned by its holder whatever a death left (ADR 0038). A disk the
// node no longer holds is skipped.
func (s *service) reconcileOwners(ctx context.Context) error {
	s.mu.Lock()
	var machines []Machine
	for _, rec := range s.records {
		if m := rec.Machine; m != nil && rec.Unreadable == "" && len(m.Disks) > 0 {
			machines = append(machines, m.clone())
		}
	}
	s.mu.Unlock()

	var errs []error
	for _, m := range machines {
		for _, a := range m.Disks {
			if err := s.disks.Give(ctx, a.Disk, ownerOf(m)); err != nil && !errors.Is(err, ErrDiskAbsent) {
				errs = append(errs, fmt.Errorf("give disk %q to Machine %q: %w", a.Disk, m.ID, err))
			}
		}
	}
	return errors.Join(errs...)
}

// faultRestored records a Running Machine as Faulted with the reason.
func (s *service) faultRestored(ctx context.Context, rec *Record, format string, args ...any) error {
	next := rec.Machine.clone()
	next.State, next.FailureReason = StateFaulted, fmt.Sprintf(format, args...)
	if err := s.commit(ctx, rec, next); err != nil {
		s.setMachine(rec, &next)
		return fmt.Errorf("record the restored state of %q: %w", rec.ID, err)
	}
	return nil
}

// reconcileNetwork brings the node's network, which outlives micad, to what the
// records now say. It runs after the supervisors are settled, so a Machine
// with no VMM is no longer Running or Paused and holds no tap. A Running or
// Paused Machine whose network the port could not restore cannot be vouched
// for, so it is Faulted, and the daemon goes on to serve the rest.
func (s *service) reconcileNetwork(ctx context.Context) error {
	s.mu.Lock()
	var machines []Machine
	for _, rec := range s.records {
		if rec.Machine != nil && rec.Unreadable == "" {
			machines = append(machines, rec.Machine.clone())
		}
	}
	s.mu.Unlock()

	lost, err := s.network.Reconcile(ctx, machines)
	if err != nil {
		return fmt.Errorf("reconcile the network: %w", err)
	}
	var errs []error
	for _, id := range lost {
		rec, ok := s.lookup(id)
		if !ok || rec.Machine == nil || (rec.Machine.State != StateRunning && rec.Machine.State != StatePaused) {
			continue
		}
		next := rec.Machine.clone()
		next.State, next.FailureReason = StateFaulted, reasonNetworkLost
		if err := s.commit(ctx, rec, next); err != nil {
			s.setMachine(rec, &next)
			errs = append(errs, fmt.Errorf("record the restored state of %q: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// endUnclaimed terminates the supervisor of a Machine the records do not say is
// running and withdraws its network. A recorded Machine whose VMM cannot be
// ended, or whose network cannot be removed, is Faulted; an unrecorded one is
// an error.
func (s *service) endUnclaimed(ctx, ending context.Context, id MachineID, rec *Record, recorded bool) error {
	failure := ""
	unended := false
	var cause error
	if err := s.supervisor.Terminate(ending, id); err != nil {
		cause, unended = err, true
		failure = "a supervisor that no record claimed was found" + vmmNotGone + err.Error()
	} else if recorded && rec.Machine != nil {
		s.dropSharedMemory(id)
		if err := s.network.Withdraw(ctx, id); err != nil {
			cause = err
			failure = fmt.Sprintf("a supervisor that no record claimed was ended and the network could not be removed: %v", err)
		}
	}
	switch {
	case cause == nil:
		return nil
	case !recorded || rec.Machine == nil:
		return fmt.Errorf("end the unclaimed supervisor of %q: %w", id, cause)
	}
	next := rec.Machine.clone()
	next.State, next.FailureReason, next.EndPending = StateFaulted, failure, unended
	if err := s.commit(ctx, rec, next); err != nil {
		s.setMachine(rec, &next)
		return fmt.Errorf("record the restored state of %q: %w", id, err)
	}
	return nil
}

// interrupted states whether the record is of a restore that left something for
// settleInterrupted to clear away.
func (r *Record) interrupted() bool {
	return r.Unreadable == "" && r.Machine == nil && r.Request.Interrupted
}

// settleInterruptedRestores settles every marked restore at a start. One that
// cannot be settled is logged and keeps its mark, which refuses its identifier
// alone: the node's other Machines do not wait for it. One whose VMM is not
// gone is a Machine from here on (holdInterrupted).
func (s *service) settleInterruptedRestores(ctx, ending context.Context) {
	s.mu.Lock()
	var ids []MachineID
	for id, rec := range s.records {
		if rec.interrupted() {
			ids = append(ids, id)
		}
	}
	s.mu.Unlock()
	for _, id := range ids {
		if held, err := s.holdInterrupted(ctx, ending, id); err != nil {
			slog.Error("the Machine of an interrupted restore, whose VMM is not gone yet, is not recorded", "machine", id, "error", err)
		} else if held {
			continue
		}
		if err := s.settleInterrupted(ctx, ending, id); err != nil {
			slog.Error("an interrupted restore is not cleared away; the next start or call for its identifier tries again", "machine", id, "error", err)
		}
	}
}

// holdInterrupted makes the Machine an interrupted restore was making exist if
// its VMM is not gone, as a failed restore does (faultedRestore): Faulted and
// holding its network, UID and disks, until Watch has ended the VMM or a Delete
// does. It reports whether it did.
func (s *service) holdInterrupted(ctx, ending context.Context, id MachineID) (bool, error) {
	marked, _ := s.lookup(id)
	if marked.Request.Restoring == nil {
		return false, nil
	}
	ended := s.supervisor.Terminate(ending, id)
	if ended == nil {
		return false, nil
	}
	m := marked.Request.Restoring.clone()
	if err := s.uids.restoreMachine(id, m.User.UID); err != nil {
		return false, err
	}
	if busy, holder, ok := s.claim(id, append(diskIDs(m.Disks), m.RootDisk)...); !ok {
		s.uids.ReleaseMachine(id)
		return false, fmt.Errorf("disk %q is %s", busy, holderIs(holder))
	}
	asked := marked.Request
	asked.Interrupted, asked.Restoring = false, nil
	m.State, m.EndPending = StateFaulted, true
	m.FailureReason = asked.Failure.Reason + vmmNotGone + ended.Error()
	rec := &Record{ID: id, Request: asked}
	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()
	if err := s.commit(ctx, rec, m); err != nil {
		// Held in memory; the record keeps the mark for the next start.
		s.setMachine(rec, &m)
		return true, err
	}
	return true, nil
}

// settleInterrupted clears away what a restore of id left when micad's end cut
// it short, or when it could not remove its root disk itself: it ends the VMM,
// then removes the root disk, so that id can be used again. Without a marked
// record it does nothing. An error leaves the mark, and the caller takes and
// records nothing under id. The disks of the claims are no disks of the node
// and are not touched. The caller holds id's lock, or is the start.
func (s *service) settleInterrupted(ctx, ending context.Context, id MachineID) error {
	rec, ok := s.lookup(id)
	if !ok || !rec.interrupted() {
		return nil
	}
	if err := s.supervisor.Terminate(ending, id); err != nil {
		return fail(ErrPreconditionFailed, "an interrupted restore of %q left a VMM that could not be ended: %v", id, err)
	}
	// Also ErrNotAttempted: a cgroup that stays keeps the mark.
	if err := s.supervisor.RemoveState(ending, id); err != nil {
		return fail(ErrPreconditionFailed, "remove the state an interrupted restore of %q left: %v", id, err)
	}
	if err := s.releaseSharedMemory(id); err != nil {
		return fail(ErrPreconditionFailed, "remove the shared memory an interrupted restore of %q left: %v", id, err)
	}
	// Held, so that no other Machine takes the disk while it is removed.
	root := RootDiskID(id)
	if busy, holder, ok := s.claim(id, root); !ok {
		return fail(ErrPreconditionFailed, "the root disk %q of an interrupted restore is kept: it is %s", busy, holderIs(holder))
	}
	defer s.release(root)
	switch disk, err := s.disks.Get(ctx, root); {
	case errors.Is(err, ErrDiskAbsent):
	case err != nil:
		return fail(ErrPreconditionFailed, "read the root disk %q of an interrupted restore: %v", root, err)
	default:
		if reason := s.keepRestored(ctx, rec, disk); reason != "" {
			return fail(ErrPreconditionFailed, "the root disk %q of an interrupted restore is kept: %s", root, reason)
		}
	}
	// Also where it is gone, since a removal is durable only with this one.
	if err := s.disks.Remove(ctx, root); err != nil {
		return fail(ErrPreconditionFailed, "remove the root disk %q of an interrupted restore: %v", root, err)
	}
	settled := *rec
	settled.Request.Interrupted, settled.Request.Restoring = false, nil
	if err := s.store.Save(ctx, settled); err != nil {
		return fail(ErrPreconditionFailed, "record the interrupted restore of %q as cleared away: %v", id, err)
	}
	s.mu.Lock()
	s.records[id] = &settled
	s.mu.Unlock()
	return nil
}

// keepRestored is why the root disk of an interrupted restore is not removed,
// or empty: the snapshot it is a copy of is not there to be copied again, or it
// may be another's by now. The caller holds the disk's slot, so no Machine micad
// knows names it.
func (s *service) keepRestored(ctx context.Context, rec *Record, disk DiskEntry) string {
	if disk.Request != "" {
		return "Create disk made it"
	}
	s.mu.Lock()
	unreadable := false
	for _, other := range s.records {
		unreadable = unreadable || other.Unreadable != ""
	}
	s.mu.Unlock()
	if unreadable {
		return "a Machine whose record cannot be read may name it"
	}
	if _, _, err := s.snapshots.Get(ctx, rec.Request.Snapshot, s.driver.Info().IndexedState...); err != nil {
		return fmt.Sprintf("its snapshot %q cannot be read: %v", rec.Request.Snapshot, err)
	}
	return ""
}

// bootChanged states whether the host's boot is not the one m began its last
// start in: its VMM ended with that boot (ADR 0062). It is false for a Machine
// without RestartOnBoot and where the boot is not known.
func (s *service) bootChanged(m Machine) bool {
	boot := s.bootID()
	return m.RestartOnBoot && m.StartedInBoot != "" && boot != "" && m.StartedInBoot != boot
}

// settleInterruptedStart settles a Machine whose record says a start began and
// no state followed: micad or its host went down during the start. A Machine
// with RestartOnBoot whose host's boot has changed is marked for a restart; the
// record's commit clears the boot the start began in either way. ended is what
// Terminate said of the VMM that start may have left: one that is not gone
// keeps all the Machine holds, as in vacate.
func (s *service) settleInterruptedStart(ctx context.Context, rec *Record, ended error) error {
	next := rec.Machine.clone()
	switch {
	case ended != nil:
		next.FailureReason = "micad ended during the start"
		s.vacate(ctx, &next, ended)
	case s.bootChanged(next):
		next.RestartPending = true
		next.State = StateStopped
		next.FailureReason = reasonVMMEnded + ": the host's boot changed during the start"
	}
	if err := s.commit(ctx, rec, next); err != nil {
		s.setMachine(rec, &next)
		return fmt.Errorf("record the restored state of %q: %w", rec.ID, err)
	}
	return nil
}

// settleLapsed vacates a Machine found without a supervisor with the reason its
// own fence gives, and the time the fence lapsed.
func (s *service) settleLapsed(ctx context.Context, rec *Record, reason string, at time.Time, ended error) error {
	next := rec.Machine.clone()
	next.FailureReason, next.FenceLapsedAt = reason, at
	s.vacate(ctx, &next, ended)
	if err := s.commit(ctx, rec, next); err != nil {
		s.setMachine(rec, &next)
		return fmt.Errorf("record the restored state of %q: %w", rec.ID, err)
	}
	return nil
}

// settleRestored vacates a Machine found without a supervisor. One that ends
// Stopped with restart set is marked for the restart ADR 0062 describes.
func (s *service) settleRestored(ctx context.Context, rec *Record, reason string, end *ExecRecord, restart bool, ended error) error {
	next := rec.Machine.clone()
	next.FailureReason, next.EntrypointEnd = reason, end
	s.vacate(ctx, &next, ended)
	next.RestartPending = restart && next.State == StateStopped
	if err := s.commit(ctx, rec, next); err != nil {
		// The record could not be updated: hold the finding in memory.
		s.setMachine(rec, &next)
		return fmt.Errorf("record the restored state of %q: %w", rec.ID, err)
	}
	return nil
}
