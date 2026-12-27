package machine

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrSharedMemoryExhausted is shared memory the node has no room for: over
	// the node's limit, or more than the host has available.
	ErrSharedMemoryExhausted = errors.New("the node has no room for the shared memory")
	// ErrSharedMemoryLost is a Machine whose VMM sees no directory micad can
	// put shared memory in: the VMM started before the node had one, or micad
	// started again without the mounts of the micad before it.
	ErrSharedMemoryLost = errors.New("micad has no shared memory directory in common with the Machine's VMM")
)

// SharedMemory holds the memory each Machine's guest shares with the host, one
// file for a Machine (ADR 0214 item 2).
type SharedMemory interface {
	// Dir makes the Machine's directory, which its VMM is started with, and
	// returns its path. It is called only while the Machine has no VMM, whose
	// root would not see a directory made after it.
	Dir(id MachineID) (string, error)
	// Make puts new, zeroed memory of sizeBytes in the Machine's directory, the
	// user's to open, in place of any before it. It makes no directory: a
	// Machine that has none is ErrSharedMemoryLost, and memory there is no room
	// for ErrSharedMemoryExhausted.
	Make(id MachineID, user User, sizeBytes uint64) error
	// Open opens the Machine's memory for reading. A Machine with none that
	// micad can reach is ErrSharedMemoryLost.
	Open(id MachineID) (*os.File, error)
	// Remove removes the Machine's memory and keeps its directory, and Release
	// removes both. Neither fails for a Machine that has none.
	Remove(id MachineID) error
	Release(id MachineID) error
	// List names the Machines that have a directory.
	List() ([]MachineID, error)
}

// WithSharedMemory sets where the node keeps the memory guests share. Without
// it the node has none, and no VMM is started with a directory for it.
func WithSharedMemory(m SharedMemory) Option {
	return func(s *service) { s.sharedMemory = m }
}

// AttachSharedMemory gives the Machine sizeBytes of memory its guest shares with
// the host. A Running Machine's guest gets it now, a Created or Stopped one's at
// its next start, and each start and restore makes it anew, empty. A repeat with
// the same size succeeds, and another size is ErrPreconditionFailed.
//
// Like the calls on disks and layers it holds the Machine's lock from the VMM's
// step to the guest's: the guest finds each device by a scan of its whole bus,
// so a scan between a release and its detach would bring the device back.
func (s *service) AttachSharedMemory(ctx context.Context, id MachineID, sizeBytes uint64) error {
	if err := s.requireSharedMemory("attach shared memory"); err != nil {
		return err
	}
	if sizeBytes == 0 {
		return fail(ErrInvalid, "shared memory of 0 bytes")
	}
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.layerMachine(id, "attach shared memory")
	if err != nil {
		return err
	}
	if failure := s.vmmShares(m); failure != nil {
		return failure
	}
	if m.SharedMemoryBytes != 0 && m.SharedMemoryBytes != sizeBytes {
		return fail(ErrPreconditionFailed, "Machine %q has shared memory of %d bytes; detach it first", id, m.SharedMemoryBytes)
	}
	if m.State != StateRunning {
		next := m.clone()
		next.SharedMemoryBytes = sizeBytes
		if err := s.commit(ctx, rec, next); err != nil {
			return fail(ErrFailed, "record the shared memory: %v", err)
		}
		return nil
	}
	if m.SharedMemoryBytes != 0 {
		return s.convergeSharedMemory(ctx, rec)
	}
	// Before the VMM has the device: a guest that cannot release it would keep
	// it until the Machine stops.
	if !m.Agent.Serves(FeatureSharedMemory) {
		return fail(ErrPreconditionFailed, "the Guest Agent of Machine %q does not serve %s; stop and start the Machine, which gives it the node's agent", id, FeatureSharedMemory)
	}
	next := m.clone()
	next.SharedMemoryBytes, next.SharedMemoryID = sizeBytes, rand.Text()
	if err := s.sharedMemory.Make(id, m.User, sizeBytes); err != nil {
		return sharedMemoryFailure(id, err)
	}
	if err := s.commit(ctx, rec, next); err != nil {
		s.dropSharedMemory(id)
		return fail(ErrFailed, "record the shared memory: %v", err)
	}
	return s.plugSharedMemory(ctx, rec, m)
}

// sharedMemoryAnswer is how long a guest may take to find its shared memory or
// to let go of it. The Machine's lock is held meanwhile and a stop waits for it,
// so it is far shorter than the bound of a call. A call may ask twice, and a
// Driver may wait for the guest to eject the device in between.
const sharedMemoryAnswer = 10 * time.Second

func (s *service) guestFindsSharedMemory(ctx context.Context, id MachineID) error {
	ctx, cancel := context.WithTimeout(ctx, s.sharedMemoryAnswer)
	defer cancel()
	return s.guest.FindSharedMemory(ctx, id)
}

func (s *service) guestReleasesSharedMemory(ctx context.Context, id MachineID) error {
	ctx, cancel := context.WithTimeout(ctx, s.sharedMemoryAnswer)
	defer cancel()
	return s.guest.ReleaseSharedMemory(ctx, id)
}

// plugSharedMemory gives the memory that was made to the running VMM and has the
// guest find it. A step that fails is undone and the record set back to without.
func (s *service) plugSharedMemory(ctx context.Context, rec *Record, without Machine) error {
	id := rec.ID
	err := s.driver.AttachSharedMemory(ctx, id)
	if err == nil {
		if err = s.guestFindsSharedMemory(ctx, id); err == nil {
			return nil
		}
		ctx, cancel := s.compensating(ctx)
		defer cancel()
		// The guest may have the device and have failed after it, and Firecracker
		// takes back only what the guest let go of.
		_ = s.guestReleasesSharedMemory(ctx, id)
		if derr := s.driver.DetachSharedMemory(ctx, id); derr != nil {
			return s.diverged(rec, "the shared memory is on the VMM, the guest could not find it (%v) and the Driver could not detach it: %v", err, derr)
		}
	}
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	if cerr := s.commit(ctx, rec, without); cerr != nil {
		return s.unrecorded(rec, cerr)
	}
	s.dropSharedMemory(id)
	return fail(ErrFailed, "attach the shared memory: %v", err)
}

// convergeSharedMemory answers an attach of what the Running Machine's record
// has: memory its VMM lacks is made and plugged now.
func (s *service) convergeSharedMemory(ctx context.Context, rec *Record) error {
	m := *rec.Machine
	has, err := s.driver.HasSharedMemory(ctx, m.ID)
	if err != nil {
		return fail(ErrFailed, "read the shared memory of the VMM of Machine %q: %v", m.ID, err)
	}
	if has {
		if err := s.guestFindsSharedMemory(ctx, m.ID); err != nil {
			return fail(ErrFailed, "the guest of Machine %q could not find its shared memory, which the VMM has: %v", m.ID, err)
		}
		return nil
	}
	if err := s.sharedMemory.Make(m.ID, m.User, m.SharedMemoryBytes); err != nil {
		return sharedMemoryFailure(m.ID, err)
	}
	without, next := m.clone(), m.clone()
	without.SharedMemoryBytes, next.SharedMemoryID = 0, rand.Text()
	if err := s.commit(ctx, rec, next); err != nil {
		s.dropSharedMemory(m.ID)
		return fail(ErrFailed, "record the shared memory: %v", err)
	}
	return s.plugSharedMemory(ctx, rec, without)
}

// DetachSharedMemory takes the shared memory from the Machine: a program of the
// guest that maps it is ended by its kernel. A Machine that has none succeeds.
func (s *service) DetachSharedMemory(ctx context.Context, id MachineID) error {
	if err := s.requireSharedMemory("detach shared memory"); err != nil {
		return err
	}
	defer s.lock(id)()
	ctx, cancel := s.accepted(ctx, 0)
	defer cancel()
	rec, m, err := s.layerMachine(id, "detach shared memory")
	if err != nil {
		return err
	}
	if m.SharedMemoryBytes == 0 {
		return nil
	}
	if m.State == StateRunning {
		if err := s.guestReleasesSharedMemory(ctx, id); err != nil {
			return fail(ErrFailed, "the guest could not release the shared memory: %v", err)
		}
		if err := s.driver.DetachSharedMemory(ctx, id); err != nil {
			ctx, cancel := s.compensating(ctx)
			defer cancel()
			_ = s.guestFindsSharedMemory(ctx, id)
			return fail(ErrFailed, "detach the shared memory: %v", err)
		}
	}
	next := m.clone()
	next.SharedMemoryBytes = 0
	if err := s.commit(ctx, rec, next); err != nil {
		return s.unrecorded(rec, err)
	}
	s.dropSharedMemory(id)
	return nil
}

// beginRun names the run of a VMM that was started or restored, and the memory
// that was made for it.
func (m *Machine) beginRun() {
	m.Run = rand.Text()
	if m.SharedMemoryBytes != 0 {
		m.SharedMemoryID = rand.Text()
	}
}

// OpenedMemory is a Machine's shared memory open for reading.
type OpenedMemory struct {
	File *os.File
	// Run is Machine.Run, and ID Machine.SharedMemoryID.
	Run, ID string
}

// OpenSharedMemory opens the Running Machine's shared memory for reading. The
// file is of the run it answers: the Machine's next start has another.
func (s *service) OpenSharedMemory(_ context.Context, id MachineID) (OpenedMemory, error) {
	if err := s.requireSharedMemory("open shared memory"); err != nil {
		return OpenedMemory{}, err
	}
	defer s.lock(id)()
	rec, err := s.machine(id)
	if err != nil {
		return OpenedMemory{}, err
	}
	m := *rec.Machine
	if m.State != StateRunning {
		return OpenedMemory{}, fail(ErrPreconditionFailed, "Machine %q is %s; its shared memory needs Running", id, m.State)
	}
	if m.SharedMemoryBytes == 0 {
		return OpenedMemory{}, fail(ErrPreconditionFailed, "Machine %q has no shared memory", id)
	}
	f, err := s.sharedMemory.Open(id)
	if err != nil {
		return OpenedMemory{}, sharedMemoryFailure(id, err)
	}
	return OpenedMemory{File: f, Run: m.Run, ID: m.SharedMemoryID}, nil
}

func (s *service) requireSharedMemory(call string) error {
	if s.sharedMemory == nil {
		return fail(ErrUnsupported, "%s: the node shares no memory with guests; its configuration has no shared_memory section", call)
	}
	return nil
}

// requireSharedMemoryOf refuses records of Machines that have shared memory on
// a node whose configuration no longer has any: nothing would free it when
// their VMMs end, and no call could take it from them.
func (s *service) requireSharedMemoryOf(records []Record) error {
	if s.sharedMemory != nil {
		return nil
	}
	var ids []string
	for _, rec := range records {
		if rec.Machine != nil && rec.Machine.SharedMemoryBytes != 0 {
			ids = append(ids, string(rec.ID))
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return fmt.Errorf("the configuration has no shared_memory section and these Machines have shared memory: %s; put the section back, detach the memory of each or delete it, and then take the section out", strings.Join(ids, ", "))
}

// SharesMemory reports whether the Driver's VMM of the version, which may be an
// older one that still runs or that a snapshot was made by, is given shared
// memory. A version that is not numbers between dots is not.
func (i DriverInfo) SharesMemory(version string) bool {
	if i.SharedMemoryFrom == "" {
		return true
	}
	have, from := strings.Split(version, "."), strings.Split(i.SharedMemoryFrom, ".")
	for n := range max(len(have), len(from)) {
		var h, f int
		var err error
		if n < len(have) {
			if h, err = strconv.Atoi(have[n]); err != nil {
				return false
			}
		}
		if n < len(from) {
			if f, err = strconv.Atoi(from[n]); err != nil {
				return false
			}
		}
		if h != f {
			return h > f
		}
	}
	return true
}

// vmmShares refuses shared memory where the VMM the Machine runs in, or would
// be started in, is older than those given any.
func (s *service) vmmShares(m Machine) *Error {
	info := s.driver.Info()
	if v := m.runningVMM(info); v != "" && !info.SharesMemory(v) {
		return fail(ErrPreconditionFailed, "Machine %q runs in %s %s, and shared memory needs %s or later; stop and start the Machine, which runs it in the node's %s", m.ID, info.Name, v, info.SharedMemoryFrom, info.Version)
	}
	if m.runningVMM(info) == "" && !info.SharesMemory(info.Version) {
		return fail(ErrUnsupported, "shared memory needs %s %s or later; the node has %s", info.Name, info.SharedMemoryFrom, info.Version)
	}
	return nil
}

func sharedMemoryFailure(id MachineID, err error) *Error {
	switch {
	case errors.Is(err, ErrSharedMemoryExhausted):
		return fail(ErrExhausted, "%v", err)
	case errors.Is(err, ErrSharedMemoryLost):
		return fail(ErrPreconditionFailed, "Machine %q: %v; stop and start the Machine", id, err)
	}
	return fail(ErrFailed, "the shared memory: %v", err)
}

// readySharedMemory makes the directory a VMM that is to start is given, and the
// memory the Machine has in it. It returns no directory on a node with none.
func (s *service) readySharedMemory(m Machine) (string, *Error) {
	if s.sharedMemory == nil {
		if m.SharedMemoryBytes != 0 {
			return "", fail(ErrPreconditionFailed, "Machine %q has shared memory and the node's configuration has no shared_memory section", m.ID)
		}
		return "", nil
	}
	if m.SharedMemoryBytes != 0 {
		if failure := s.vmmShares(m); failure != nil {
			return "", failure
		}
	}
	dir, err := s.sharedMemory.Dir(m.ID)
	if err == nil && m.SharedMemoryBytes != 0 {
		err = s.sharedMemory.Make(m.ID, m.User, m.SharedMemoryBytes)
	}
	if err != nil {
		return "", sharedMemoryFailure(m.ID, err)
	}
	return dir, nil
}

// dropSharedMemory frees the memory of a Machine no VMM maps it for any more. A
// failure keeps the memory until the Machine's next start or its removal, and
// changes no outcome.
func (s *service) dropSharedMemory(id MachineID) {
	if s.sharedMemory == nil {
		return
	}
	if err := s.sharedMemory.Remove(id); err != nil {
		slog.Warn("the shared memory of a Machine could not be freed", "machine", id, "error", err)
	}
}

// releaseSharedMemory removes all the node has of the Machine's shared memory.
func (s *service) releaseSharedMemory(id MachineID) error {
	if s.sharedMemory == nil {
		return nil
	}
	return s.sharedMemory.Release(id)
}

// sweepSharedMemory frees, at micad's start, the memory of Machines that have no
// VMM and removes the directories of those no record holds. An orphan's VMM still
// runs, so its memory stays.
func (s *service) sweepSharedMemory() error {
	if s.sharedMemory == nil {
		return nil
	}
	ids, err := s.sharedMemory.List()
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		if s.isOrphan(id) {
			continue
		}
		rec, recorded := s.lookup(id)
		switch {
		case !recorded || rec.Machine == nil && !rec.interrupted():
			errs = append(errs, s.sharedMemory.Release(id))
		case rec.Machine != nil && (rec.Machine.State == StateCreated || rec.Machine.State == StateStopped):
			s.dropSharedMemory(id)
		}
	}
	return errors.Join(errs...)
}

// settleSharedMemory brings the record of a Running Machine into agreement with
// its VMM, as settleLayer does for a layer. The guest is asked by Watch, so that
// none holds up micad's start.
func (s *service) settleSharedMemory(ctx context.Context, rec *Record) error {
	if rec.Machine.SharedMemoryBytes == 0 {
		return nil
	}
	has, err := s.driver.HasSharedMemory(ctx, rec.ID)
	if err != nil {
		return s.faultRestored(ctx, rec, "the shared memory of the VMM could not be read after micad restarted: %v", err)
	}
	if has {
		s.mu.Lock()
		s.unfound[rec.ID] = rec.Machine.SharedMemoryID
		s.mu.Unlock()
		return nil
	}
	next := rec.Machine.clone()
	next.SharedMemoryBytes = 0
	if err := s.commit(ctx, rec, next); err != nil {
		s.setMachine(rec, &next)
		return err
	}
	s.dropSharedMemory(rec.ID)
	return nil
}

// findRestored has the guest of each Machine that Restore found with shared
// memory find it again, side by side.
func (s *service) findRestored(ctx context.Context) {
	s.mu.Lock()
	unfound := s.unfound
	s.unfound = map[MachineID]string{}
	s.mu.Unlock()
	for id, memory := range unfound {
		s.restarts.Go(func() { s.findAgain(ctx, id, memory) })
	}
}

// findAgain has the guest find the memory it had before micad restarted. A guest
// that answers that it cannot is Faulted. One that gives no answer may only be
// busy: its record stays, and the next attach or detach asks it again.
func (s *service) findAgain(ctx context.Context, id MachineID, memory string) {
	defer s.lock(id)()
	rec, err := s.machine(id)
	if err != nil {
		return
	}
	if m := rec.Machine; m.State != StateRunning || m.SharedMemoryBytes == 0 || m.SharedMemoryID != memory {
		return
	}
	err = s.guestFindsSharedMemory(ctx, id)
	switch {
	case err == nil:
		return
	case errors.Is(err, ErrGuestUnreachable), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		slog.Warn("a guest did not say after micad restarted whether it has its shared memory", "machine", id, "error", err)
		return
	}
	ctx, cancel := s.compensating(ctx)
	defer cancel()
	if err := s.faultRestored(ctx, rec, "the shared memory is on the VMM and the guest could not find it after micad restarted: %v", err); err != nil {
		slog.Warn("a Machine whose guest lost its shared memory could not be recorded", "machine", id, "error", err)
	}
}
