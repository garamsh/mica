package fencing

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

func (s *service) Reconcile(ctx context.Context, machines Machines, endBy time.Time) error {
	if err := s.loadFences(ctx); err != nil {
		return err
	}
	s.order.Lock()
	rec, ok, err := s.store.Load(ctx)
	if err != nil {
		s.order.Unlock()
		return fmt.Errorf("load the deadline record: %w", err)
	}
	s.mu.Lock()
	s.machines = machines
	s.mu.Unlock()

	switch {
	case !ok, rec.BootID != s.clock.BootID():
		// No record, or a reboot: no supervisor or VM survived it, and the
		// deadline is not armed until a renewal arms it.
		s.set(nil, false, 0)
		s.order.Unlock()
		return nil
	case s.clock.Now() >= rec.Expiry:
		// A passed expiry is never extended: everything stops first.
		s.set(&rec, false, 0)
		s.order.Unlock()
		return s.expire(ctx, endBy)
	}

	// Otherwise the recorded expiry is passed to each supervisor that
	// survived, and the time left is what is left of it, never the length. A
	// supervisor that cannot be reached still enforces the earlier expiry it
	// holds (ADR 0003), so it is not an error here.
	s.set(&rec, false, EventArmed)
	live, err := s.sup.Live(ctx)
	if err != nil {
		s.order.Unlock()
		return fmt.Errorf("list the supervisors: %w", err)
	}
	for _, sv := range live {
		_ = s.sup.SetExpiry(ctx, sv.Machine, s.effective(sv.Machine, rec.Expiry))
	}
	s.order.Unlock()
	return nil
}

func (s *service) Run(ctx context.Context) error {
	for {
		s.mu.Lock()
		rec, changed, expired := s.rec, s.changed, s.expired
		left := len(s.unended)+len(s.held) > 0
		s.mu.Unlock()

		if rec == nil || expired {
			var again <-chan time.Time
			if left {
				again = time.After(againEvery)
			}
			select {
			case <-changed:
			case <-again:
				s.expireAgain(ctx)
			case <-ctx.Done():
				return ctx.Err()
			}
			continue
		}

		// Wait for the expiry, or for a renewal that moves it.
		wait, cancel := context.WithCancel(ctx)
		go func() {
			select {
			case <-changed:
				cancel()
			case <-wait.Done():
			}
		}()
		err := s.clock.Wait(wait, rec.Expiry)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue
		}
		if err := s.expire(ctx, time.Now().Add(expireTimeout)); err != nil {
			return err
		}
	}
}

const (
	// expireTimeout bounds how long an expiry that passes while micad serves waits
	// for the VMMs, all of them together.
	expireTimeout = 10 * time.Second
	// againEvery is how often Run goes on with what an expiry left.
	againEvery = time.Second
	// againTimeout bounds how long one such pass waits, since a renewal waits for
	// it. The VMMs have been killed by then, so a look is enough.
	againTimeout = 100 * time.Millisecond
)

// expire stops every Machine by force if the expiry has passed: no grace
// period, supervisors killed through their port, disks kept. Nothing starts
// again until a later renewal.
//
// It waits for the VMMs no longer than endBy, and one that is not gone by then
// is not an error: micad serves the other Machines, and Run and the lifecycle go
// on to end it. Until each has ended the deadline is expired and not stopped,
// whatever the records say. The fence holds without that end (ADR 0228). No
// guest code runs past the expiry: the supervisor counts it by itself, and its
// end, by that or by micad's kill, kills every process of its PID namespace,
// after which no vCPU enters the guest. And the Machine is Faulted until the VMM
// is gone, a state no start is accepted in, whatever renewal comes meanwhile.
func (s *service) expire(ctx context.Context, endBy time.Time) error {
	s.order.Lock()
	rec, stopped, machines := s.current()
	if rec == nil || stopped || s.clock.Now() < rec.Expiry {
		s.order.Unlock()
		return nil
	}
	ids, err := s.mayRun(ctx)
	if err != nil {
		s.order.Unlock()
		return err
	}
	s.mu.Lock()
	s.endedByExpiry = make(map[machine.MachineID]bool, len(ids))
	for _, id := range ids {
		s.endedByExpiry[id] = true
	}
	s.mu.Unlock()
	unended := s.end(ctx, ids, endBy)
	for _, id := range unended {
		slog.Warn("a VMM has not ended at the fencing expiry; micad goes on to end it", "machine", id)
	}
	s.expireTo(rec, unended, nil)
	s.events.Deadline(EventExpired)
	s.order.Unlock()

	// The supervisors are killed; the lifecycle learns that its Machines stopped.
	all, err := machines.List(ctx)
	if err != nil {
		return fmt.Errorf("list the Machines: %w", err)
	}
	var settle []machine.MachineID
	for _, m := range all {
		if m.State == machine.StateRunning || m.State == machine.StatePaused || m.State == machine.StateFaulted {
			settle = append(settle, m.ID)
		}
	}
	s.settle(ctx, rec, machines, settle, endBy)
	return nil
}

// expireAgain goes on with what an expiry left, unless a renewal has armed the
// deadline since. The VMMs are ended under the ordering lock, so that none it
// ends was started after such a renewal.
func (s *service) expireAgain(ctx context.Context) {
	s.order.Lock()
	s.mu.Lock()
	rec, expired, machines, unended, held := s.rec, s.expired, s.machines, s.unended, s.held
	s.mu.Unlock()
	if !expired {
		s.order.Unlock()
		return
	}
	endBy := time.Now().Add(againTimeout)
	s.expireTo(rec, s.end(ctx, unended, endBy), held)
	s.order.Unlock()
	s.settle(ctx, rec, machines, held, endBy)
}

// mayRun lists the Machines that may have a VMM: those with a supervisor, and
// those with a state directory, which stays while a VMM that outlived its
// supervisor does. Neither asks the records, which do not name a Machine that is
// being restored.
func (s *service) mayRun(ctx context.Context) ([]machine.MachineID, error) {
	live, err := s.sup.Live(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the supervisors: %w", err)
	}
	ids, err := s.sup.ListState(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the state directories: %w", err)
	}
	for _, sv := range live {
		if !slices.Contains(ids, sv.Machine) {
			ids = append(ids, sv.Machine)
		}
	}
	return ids, nil
}

// end ends the Machines' VMMs side by side, waiting no longer than endBy, and
// returns those whose end it could not confirm.
func (s *service) end(ctx context.Context, ids []machine.MachineID, endBy time.Time) []machine.MachineID {
	ctx, cancel := context.WithDeadline(ctx, endBy)
	defer cancel()
	return failing(ids, func(id machine.MachineID) bool { return s.sup.Terminate(ctx, id) == nil })
}

// settle has the lifecycle record that the Machines stopped, and keeps those a
// call holds for the next pass, if rec is still the deadline.
func (s *service) settle(ctx context.Context, rec *Record, machines Machines, ids []machine.MachineID, endBy time.Time) {
	held := failing(ids, func(id machine.MachineID) bool { return machines.Expire(ctx, id, endBy) })
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec == rec {
		s.held = held
	}
}

// failing calls do for each Machine, side by side, and returns those it is false
// for.
func failing(ids []machine.MachineID, do func(machine.MachineID) bool) []machine.MachineID {
	done := make([]bool, len(ids))
	var all sync.WaitGroup
	for i, id := range ids {
		all.Go(func() { done[i] = do(id) })
	}
	all.Wait()
	var out []machine.MachineID
	for i, id := range ids {
		if !done[i] {
			out = append(out, id)
		}
	}
	return out
}

// expireTo records what the expiry of rec has left. The caller holds the
// ordering lock.
func (s *service) expireTo(rec *Record, unended, held []machine.MachineID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rec, s.expired, s.stopped = rec, true, len(unended) == 0
	s.unended, s.held = unended, held
}
