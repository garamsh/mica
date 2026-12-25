package fencing

import (
	"context"
	"fmt"
	"log/slog"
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
		rec, stopped, changed := s.rec, s.stopped, s.changed
		s.mu.Unlock()

		if rec == nil || stopped {
			select {
			case <-changed:
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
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

// expireTimeout bounds how long an expiry that passes while micad serves waits
// for the VMMs, all of them together.
const expireTimeout = 10 * time.Second

// expire stops every Machine by force if the expiry has passed: no grace
// period, supervisors killed through their port, disks kept. Nothing starts
// again until a later renewal.
//
// It waits for the VMMs no longer than endBy, and one that is not gone by then
// is not an error: micad serves the other Machines, and the lifecycle goes on
// to end it. The fence holds without that end (ADR 0228). No guest code runs
// past the expiry: the supervisor counts it by itself, and its end, by that or
// by micad's kill, kills every process of its PID namespace, after which no
// vCPU enters the guest. And the Machine is Faulted until the VMM is gone, a
// state no start is accepted in, whatever renewal comes meanwhile.
func (s *service) expire(ctx context.Context, endBy time.Time) error {
	s.order.Lock()
	rec, stopped, machines := s.current()
	if rec == nil || stopped || s.clock.Now() < rec.Expiry {
		s.order.Unlock()
		return nil
	}
	live, err := s.sup.Live(ctx)
	if err != nil {
		s.order.Unlock()
		return fmt.Errorf("list the supervisors: %w", err)
	}
	ending, cancel := context.WithDeadline(ctx, endBy)
	defer cancel()
	var ends sync.WaitGroup
	for _, sv := range live {
		ends.Go(func() {
			if err := s.sup.Terminate(ending, sv.Machine); err != nil {
				slog.Warn("a VMM has not ended at the fencing expiry; micad goes on to end it", "machine", sv.Machine, "error", err)
			}
		})
	}
	ends.Wait()
	s.set(rec, true, EventExpired)
	s.order.Unlock()

	// The supervisors are killed; the lifecycle learns that its Machines stopped.
	all, err := machines.List(ctx)
	if err != nil {
		return fmt.Errorf("list the Machines: %w", err)
	}
	for _, m := range all {
		if m.State == machine.StateRunning || m.State == machine.StatePaused || m.State == machine.StateFaulted {
			ends.Go(func() { machines.Expire(ctx, m.ID, endBy) })
		}
	}
	ends.Wait()
	return nil
}
