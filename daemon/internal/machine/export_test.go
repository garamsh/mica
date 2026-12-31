package machine

import (
	"context"
	"time"
)

// OnCallersContext makes a service run each call on its caller's context, as
// the lifecycle did before accepted calls were detached; it is the control of
// the tests that cancel a caller mid-call.
func OnCallersContext() Option {
	return func(s *service) {
		s.callContext = func(ctx context.Context, bound time.Duration) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, bound)
		}
	}
}

// CompensatingOnTheCallsContext makes a service run the steps that undo a
// failed call on the call's own context; it is the control of the tests that
// end a call by its bound.
func CompensatingOnTheCallsContext() Option {
	return func(s *service) {
		s.compensate = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			return ctx, func() {}
		}
	}
}

// TellingTimeBy makes a service read from now how long a pause over frozen claims
// takes and how long ago the log named a VMM that does not end.
func TellingTimeBy(now func() time.Time) Option {
	return func(s *service) { s.monotonic = now }
}

// AskingAboutSharedMemoryFor bounds each wait for the guest about its shared
// memory by d.
func AskingAboutSharedMemoryFor(d time.Duration) Option {
	return func(s *service) { s.sharedMemoryAnswer = d }
}

// AskingAboutDisksFor bounds each wait for the guest about a disk it does not
// write to by d.
func AskingAboutDisksFor(d time.Duration) Option {
	return func(s *service) { s.diskAnswer = d }
}

// SettlingFor bounds all the guest of a Machine is asked by Restore by d.
func SettlingFor(d time.Duration) Option {
	return func(s *service) { s.settleAnswer = d }
}

// SnapshotsAtOnce is how many snapshots are written at once.
const SnapshotsAtOnce = snapshotsAtOnce

// AskingAboutPluginsFor bounds the wait for the guest to merge a list of
// plugins.
func AskingAboutPluginsFor(d time.Duration) Option {
	return func(s *service) { s.pluginsAnswer = d }
}

// AskingAboutContainersFor bounds the wait for the guest's word on how its
// containers are by d.
func AskingAboutContainersFor(d time.Duration) Option {
	return func(s *service) { s.containersAnswer = d }
}

// LockCount returns how many per-Machine locks the service holds.
func LockCount(s Service) int {
	svc := s.(*service)
	svc.mu.Lock()
	defer svc.mu.Unlock()
	return len(svc.locks)
}

// LockUsers returns how many calls hold or wait for the Machine's lock.
func LockUsers(s Service, id MachineID) int {
	svc := s.(*service)
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if l := svc.locks[id]; l != nil {
		return l.users
	}
	return 0
}

// SnapshotLockCount returns how many snapshot locks the service holds.
func SnapshotLockCount(s Service) int {
	return s.(*service).snapLocks.Held()
}

// DiskLockUsers returns how many Create disk calls hold or wait for the disk's
// lock.
func DiskLockUsers(s Service, disk DiskID) int {
	return s.(*service).diskLocks.Users(disk)
}

// ObserveEnds runs one look for the VMMs that have ended, as Watch does on each
// tick.
func ObserveEnds(ctx context.Context, s Service) {
	svc := s.(*service)
	svc.observeEnds(ctx)
	svc.restarts.Wait()
}

// FindRestored has the guests find their shared memory again, as Watch does
// first, and returns when they are done.
func FindRestored(ctx context.Context, s Service) {
	svc := s.(*service)
	svc.findRestored(ctx)
	svc.restarts.Wait()
}

// RestartDue runs one pass of the restarts Watch begins on each tick, and
// returns when the starts it began have ended.
func RestartDue(ctx context.Context, s Service) {
	s.(*service).restartDue(ctx, true)
}

// EndPending runs one pass of the ends Watch begins on each tick, and returns
// when they are done.
func EndPending(ctx context.Context, s Service) {
	svc := s.(*service)
	svc.endPending(ctx)
	svc.restarts.Wait()
}

// SettleEnd settles one Machine as a look does once its listing named it, so a
// test can give it a listing that is stale.
func SettleEnd(ctx context.Context, s Service, id MachineID) {
	s.(*service).settleEnd(ctx, id)
}
