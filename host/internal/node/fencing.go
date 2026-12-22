package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// DefaultDeadlineLength is the length the node agent renews each handler's
// fencing deadline to (ADR 0195): above the time the node agent takes to
// restart, so a VM outlives that restart (ADR 0118), and short enough that a
// node agent gone for good, or cut off from the API server, leaves no VM
// running long after it.
const DefaultDeadlineLength = 5 * time.Minute

// deadlineRenewals is how many renewals fall within one length, so that a
// renewal or two may fail before the deadline passes.
const deadlineRenewals = 4

// deadlineRetry is the longest wait before a failed renewal is tried again.
const deadlineRetry = 5 * time.Second

// deadlineCallTimeout bounds one call to a handler's micad, so that a handler
// that does not answer holds up neither the shim API's start nor another
// handler's renewal for long.
const deadlineCallTimeout = 10 * time.Second

// errUnreached is a renewal withheld because the API server was not reached
// recently enough.
var errUnreached = errors.New("the API server was not reached within a renewal period: the deadline is left to run out")

// Reach is the proof that the node agent reaches the API server: the start of
// its last renewal of the node's Lease that the API server accepted, zero
// before the first.
type Reach interface {
	Reached() time.Time
}

// Fencer is the client of each handler's micad that arms its fencing deadline
// and renews it (ADR 0195): micad refuses every start and restore while the
// deadline is not armed, and stops every Machine when it passes. With a
// Reach, a renewal is sent only while the node's Lease was renewed within a
// renewal period and a retry, so a node cut off from the API server lets the
// deadline pass.
type Fencer struct {
	runtimes Runtimes
	length   time.Duration
	period   time.Duration
	retry    time.Duration
	call     time.Duration
	reach    Reach
	log      *slog.Logger
	now      func() time.Time
	// fences is each handler's renewal state; each is touched by one
	// renewal at a time, Arm's or Run's.
	fences map[string]*fence
	// unreached is set while renewals are withheld for want of the API
	// server, so the change is logged once each way.
	unreached bool
}

// fence is one handler's deadline as the node agent last saw it.
type fence struct {
	// number is the last renewal number sent; known is false until it was
	// read from the handler's micad, which keeps it across the node agent's
	// restarts.
	number uint64
	known  bool
	// acked is when the last renewal was acknowledged, zero before the first.
	acked time.Time
	// failing is set while the last renewal failed or was withheld.
	failing bool
}

// NewFencer answers the fencer of runtimes' deadlines at length, renewed
// deadlineRenewals times within each length; a length of 0 is
// DefaultDeadlineLength. A nil reach renews without proof of the API server,
// for a node agent that has none.
func NewFencer(runtimes Runtimes, length time.Duration, reach Reach, log *slog.Logger) (*Fencer, error) {
	if length == 0 {
		length = DefaultDeadlineLength
	}
	if length < 0 {
		return nil, fmt.Errorf("the fencing deadline's length %s is not above zero", length)
	}
	period := length / deadlineRenewals
	f := &Fencer{
		runtimes: runtimes, length: length, period: period, retry: min(deadlineRetry, period), call: min(deadlineCallTimeout, period),
		reach: reach, log: log, now: time.Now, fences: map[string]*fence{},
	}
	for name := range runtimes {
		f.fences[name] = &fence{}
	}
	return f, nil
}

// Period is the time between two renewals of one handler's deadline.
func (f *Fencer) Period() time.Duration { return f.period }

// Arm renews each handler's deadline once, which arms one not armed. It
// answers every handler it could not renew; Run tries those again.
func (f *Fencer) Arm(ctx context.Context) error {
	return f.renewAll(ctx, slices.Collect(maps.Keys(f.runtimes)))
}

// Run renews each handler's deadline every period until ctx ends, and a
// handler whose renewal failed or was withheld sooner. It does not end the
// deadline when ctx ends: the VMs outlive the node agent until the length
// passes.
func (f *Fencer) Run(ctx context.Context) {
	for {
		wait := f.period
		for _, h := range f.fences {
			if h.failing {
				wait = f.retry
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		var due []string
		for name, h := range f.fences {
			if h.failing || f.now().Sub(h.acked) >= f.period-f.retry {
				due = append(due, name)
			}
		}
		if err := f.renewAll(ctx, due); err != nil && ctx.Err() == nil {
			f.log.Warn("renew the fencing deadline", "error", err)
		}
	}
}

// renewAll renews the named handlers' deadlines at once, so that one that does
// not answer delays no other, or none of them while the API server is not
// reached.
func (f *Fencer) renewAll(ctx context.Context, names []string) error {
	if err := f.reached(); err != nil {
		for _, name := range names {
			f.fences[name].failing = true
		}
		return err
	}
	slices.Sort(names)
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			h := f.fences[name]
			err := f.send(ctx, name, h)
			h.failing = err != nil
			if err != nil {
				errs[i] = fmt.Errorf("handler %s: %w", name, err)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// reached answers errUnreached unless renewals may go out now, and logs each
// change.
func (f *Fencer) reached() error {
	if f.reach == nil {
		return nil
	}
	last := f.reach.Reached()
	if !last.IsZero() && f.now().Sub(last) <= f.period+f.retry {
		if f.unreached {
			f.log.Info("the API server is reached again: the fencing deadline is renewed", "lease_renewed", last)
		}
		f.unreached = false
		return nil
	}
	if !f.unreached {
		f.log.Warn("the fencing deadline is not renewed while the API server is not reached: the handlers' micad stop their Machines when it passes", "lease_renewed", last, "length", f.length)
	}
	f.unreached = true
	return errUnreached
}

func (f *Fencer) send(ctx context.Context, name string, h *fence) error {
	runtime := f.runtimes[name]
	ctx, cancel := context.WithTimeout(ctx, f.call)
	defer cancel()
	if !h.known {
		got, err := runtime.InspectDeadline(ctx, &v1alpha2.InspectDeadlineRequest{})
		if err != nil {
			return fmt.Errorf("inspect the deadline: %w", err)
		}
		h.number, h.known = got.GetStatus().GetLastRenewalNumber(), true
	}
	// A renewal whose outcome is not known leaves the number spent: the next
	// is above it either way.
	h.number++
	got, err := runtime.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(f.length), RenewalNumber: h.number})
	if err != nil {
		return fmt.Errorf("renewal %d: %w", h.number, err)
	}
	applied := got.GetStatus().GetLastRenewalNumber()
	if applied != h.number {
		// Another client renewed above the number sent, which changed
		// nothing; the next renewal goes above that client's.
		h.number = max(h.number, applied)
		return fmt.Errorf("renewal %d was not applied: the handler's micad last applied %d", h.number, applied)
	}
	now := f.now()
	switch {
	case h.acked.IsZero():
		f.log.Info("armed the fencing deadline", "handler", name, "length", f.length, "renewal", h.number)
	case now.Sub(h.acked) >= f.length:
		f.log.Warn("the fencing deadline passed before this renewal armed it again: the handler's micad stopped its Machines at the expiry", "handler", name, "last_renewed", h.acked, "length", f.length)
	}
	h.acked = now
	return nil
}
