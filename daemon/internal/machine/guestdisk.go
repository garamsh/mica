package machine

import (
	"context"
	"errors"
	"time"
)

// diskAnswer is how long a guest may take to find a disk, a layer or an image,
// or to let go of one it only reads. The Guest Agent waits five seconds for a
// device to come or to go.
const diskAnswer = 30 * time.Second

// errStopWaits ends a wait of a call for a stop of its Machine.
var errStopWaits = errors.New("a stop of the Machine waits")

// plugDrive puts a drive on the VMM of a Running Machine for its guest to find.
// It does neither while a stop of the Machine waits, or the guest has drives to
// find again. The caller holds the Machine's lock.
func (s *service) plugDrive(ctx context.Context, id MachineID, dev BlockDevice) error {
	if err := s.requireFound(id); err != nil {
		return err
	}
	if s.stopWaiting(id) {
		return errStopWaits
	}
	return s.driver.AttachDisk(ctx, id, dev)
}

// guestFindsDisk has the guest find a disk within diskAnswer, or until a stop
// of the Machine waits. The caller holds the Machine's lock.
func (s *service) guestFindsDisk(ctx context.Context, id MachineID, a DiskAttachment) error {
	ctx, cancel := context.WithTimeout(ctx, s.diskAnswer)
	defer cancel()
	return s.givingWay(ctx, id, func(ctx context.Context) error { return s.guest.FindDisk(ctx, id, a) })
}

// guestReleasesDisk has the guest let go of a disk, until a stop of the Machine
// waits. One it only reads has diskAnswer. One it writes to is flushed by its
// unmount, which takes as long as the guest has data to write, so it has what is
// left of the call. The caller holds the Machine's lock.
func (s *service) guestReleasesDisk(ctx context.Context, id MachineID, disk DiskID, readOnly bool) error {
	if readOnly {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, s.diskAnswer)
		defer cancel()
	}
	return s.givingWay(ctx, id, func(ctx context.Context) error {
		return s.guest.ReleaseDisk(ctx, id, disk)
	})
}

// givingWay asks the guest what takes as long as the guest has work to do. It
// has what is left of the call, and a stop of the Machine ends the wait with
// errStopWaits. The caller holds the Machine's lock.
func (s *service) givingWay(ctx context.Context, id MachineID, ask func(context.Context) error) error {
	ctx, done := s.untilStop(ctx, id)
	defer done()
	err := ask(ctx)
	if err != nil && errors.Is(context.Cause(ctx), errStopWaits) {
		return errStopWaits
	}
	return err
}

// untilStop is ctx, ended with errStopWaits while a stop waits for the
// Machine's lock, which the caller holds, and its release.
func (s *service) untilStop(ctx context.Context, id MachineID) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.locks[id]
	l.giveWay = func() { cancel(errStopWaits) }
	if l.stops > 0 {
		l.giveWay()
	}
	return ctx, func() {
		s.mu.Lock()
		l.giveWay = nil
		s.mu.Unlock()
		cancel(nil)
	}
}

// stopWaiting reports whether a stop waits for the Machine's lock.
func (s *service) stopWaiting(id MachineID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	l := s.locks[id]
	return l != nil && l.stops > 0
}

// lockToStop is lock for a stop, which a wait under untilStop gives way to.
func (s *service) lockToStop(id MachineID) func() {
	l, leave := s.enter(id)
	s.mu.Lock()
	l.stops++
	if l.giveWay != nil {
		l.giveWay()
	}
	s.mu.Unlock()
	l.Lock()
	s.mu.Lock()
	l.stops--
	s.mu.Unlock()
	return func() {
		l.Unlock()
		leave()
	}
}
