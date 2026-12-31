package machine

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"
)

// settleAnswer is how long the guest of one Machine may take to find all its
// disks and layers again after micad starts. It is longer than an attach's for
// one, since the Machine of a guest that does not meet it is Faulted.
const settleAnswer = 2 * time.Minute

// unfound is what the VMM of a Machine has and its guest is to find again after
// micad starts: the drives added since boot, and its shared memory by its
// SharedMemoryID, empty for none.
type unfound struct {
	drives       []unfoundDrive
	sharedMemory string
}

// unfoundDrive is a disk or a layer, with what it is called in a reason.
type unfoundDrive struct {
	name string
	DiskAttachment
}

func (s *service) leaveUnfound(id MachineID, add func(*unfound)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.unfound[id]
	if u == nil {
		u = new(unfound)
		s.unfound[id] = u
	}
	add(u)
}

// FindRestored implements Service. Each Machine's lock is taken before it
// returns, so every call served after it takes its turn behind the guest's.
func (s *service) FindRestored(ctx context.Context) {
	s.mu.Lock()
	left := s.unfound
	s.unfound = map[MachineID]*unfound{}
	s.mu.Unlock()
	for id, u := range left {
		unlock := s.lock(id)
		s.restarts.Go(func() {
			for !s.findDrives(ctx, id, u.drives) {
				unlock()
				s.letStopIn(id)
				unlock = s.lock(id)
			}
			defer func() { unlock() }()
			s.findSharedMemory(ctx, id, u.sharedMemory)
		})
	}
}

// letStopIn returns once no stop waits for the Machine's lock, which the caller
// has just let go of: taken again at once, it could be taken before the stop.
func (s *service) letStopIn(id MachineID) {
	waits := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		l := s.locks[id]
		return l != nil && l.stops > 0
	}
	for waits() {
		time.Sleep(time.Millisecond)
	}
}

// findDrives has the guest find each of drives that the Machine still has, or
// Faults the Machine with a reason naming the one it could not. It reports false
// when it gave way to a stop, after which it is to look again. A Machine whose
// VMM has ended is left to observeEnds, and one that is asked while micad ends
// to the next start. The caller holds the Machine's lock.
func (s *service) findDrives(ctx context.Context, id MachineID, drives []unfoundDrive) bool {
	rec, err := s.machine(id)
	if err != nil || rec.Machine.State != StateRunning {
		return true
	}
	m := rec.Machine
	asking, cancel := context.WithTimeout(ctx, s.settleAnswer)
	defer cancel()
	for _, d := range drives {
		if !slices.Contains(m.Disks, d.DiskAttachment) && !slices.ContainsFunc(m.Layers, func(l Layer) bool { return layerDisk(l.Digest) == d.Disk }) {
			continue
		}
		err := s.givingWay(asking, id, func(ctx context.Context) error { return s.findDrive(ctx, id, d.DiskAttachment) })
		switch {
		case err == nil:
			continue
		case errors.Is(err, errStopWaits):
			return false
		case ctx.Err() != nil || s.vmmEnded(ctx, id):
			return true
		}
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		if err := s.faultRestored(ctx, rec, "%s is on the VMM and the guest could not find it after micad restarted: %v", d.name, err); err != nil {
			slog.Warn("a Machine whose guest could not find a disk could not be recorded", "machine", id, "error", err)
		}
		return true
	}
	return true
}

// findDrive has the guest find a drive, asking again while the guest is not
// reached and its VMM runs.
func (s *service) findDrive(ctx context.Context, id MachineID, a DiskAttachment) error {
	for {
		err := s.guest.FindDisk(ctx, id, a)
		if !errors.Is(err, ErrGuestUnreachable) || s.vmmEnded(ctx, id) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(s.vmmEndPoll):
		}
	}
}

// vmmEnded reports whether the Machine has no supervisor, which exits with its
// VMM.
func (s *service) vmmEnded(ctx context.Context, id MachineID) bool {
	live, err := s.supervisor.Live(ctx)
	return err == nil && !slices.Contains(live, id)
}

// findSharedMemory has the guest find the memory it had before micad restarted.
// A guest that answers that it cannot is Faulted. One that gives no answer may
// only be busy: its record stays, and the next attach or detach asks it again.
// The caller holds the Machine's lock.
func (s *service) findSharedMemory(ctx context.Context, id MachineID, memory string) {
	rec, err := s.machine(id)
	if err != nil {
		return
	}
	if m := rec.Machine; memory == "" || m.State != StateRunning || m.SharedMemoryBytes == 0 || m.SharedMemoryID != memory {
		return
	}
	err = s.givingWay(ctx, id, func(ctx context.Context) error { return s.guestFindsSharedMemory(ctx, id) })
	switch {
	case err == nil:
		return
	case errors.Is(err, errStopWaits), errors.Is(err, ErrGuestUnreachable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		slog.Warn("a guest did not say after micad restarted whether it has its shared memory", "machine", id, "error", err)
		return
	}
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	if err := s.faultRestored(ctx, rec, "the shared memory is on the VMM and the guest could not find it after micad restarted: %v", err); err != nil {
		slog.Warn("a Machine whose guest lost its shared memory could not be recorded", "machine", id, "error", err)
	}
}
