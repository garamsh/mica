package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// DefaultDeadlineLength is the length the node agent renews each handler's
// fencing deadline to (ADR 0195): above the time the node agent takes to
// restart, so a VM outlives that restart (ADR 0118), and short enough that a
// node agent gone for good leaves no VM running long after it.
const DefaultDeadlineLength = 5 * time.Minute

// deadlineRenewals is how many renewals fall within one length, so that a
// renewal or two may fail before the deadline passes.
const deadlineRenewals = 4

// deadlineRetry is the longest wait before a failed renewal is tried again.
const deadlineRetry = 5 * time.Second

// Fencer is the client of each handler's mvmd that arms its fencing deadline
// and renews it (ADR 0195): mvmd refuses every start and restore while the
// deadline is not armed, and stops every Machine when it passes.
type Fencer struct {
	runtimes Runtimes
	length   time.Duration
	period   time.Duration
	retry    time.Duration
	log      *slog.Logger
	now      func() time.Time
	// fences is each handler's renewal state, touched only by Arm and Run,
	// which run one after the other.
	fences map[string]*fence
}

// fence is one handler's deadline as the node agent last saw it.
type fence struct {
	// number is the last renewal number sent; known is false until it was
	// read from the handler's mvmd, which keeps it across the node agent's
	// restarts.
	number uint64
	known  bool
	// acked is when the last renewal was acknowledged, zero before the first.
	acked time.Time
	// failing is set while the last renewal failed.
	failing bool
}

// NewFencer answers the fencer of runtimes' deadlines at length, renewed
// deadlineRenewals times within each length; a length of 0 is
// DefaultDeadlineLength.
func NewFencer(runtimes Runtimes, length time.Duration, log *slog.Logger) (*Fencer, error) {
	if length == 0 {
		length = DefaultDeadlineLength
	}
	if length < 0 {
		return nil, fmt.Errorf("the fencing deadline's length %s is not above zero", length)
	}
	period := length / deadlineRenewals
	f := &Fencer{runtimes: runtimes, length: length, period: period, retry: min(deadlineRetry, period), log: log, now: time.Now, fences: map[string]*fence{}}
	for name := range runtimes {
		f.fences[name] = &fence{}
	}
	return f, nil
}

// Arm renews each handler's deadline once, which arms one not armed. It
// answers every handler it could not renew; Run tries those again.
func (f *Fencer) Arm(ctx context.Context) error {
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(f.runtimes)) {
		if err := f.renew(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("handler %s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

// Run renews each handler's deadline every period until ctx ends, and a
// handler whose renewal failed sooner. It does not end the deadline when ctx
// ends: the VMs outlive the node agent until the length passes.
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
		for _, name := range slices.Sorted(maps.Keys(f.runtimes)) {
			h := f.fences[name]
			if !h.failing && f.now().Sub(h.acked) < f.period-f.retry {
				continue
			}
			if err := f.renew(ctx, name); err != nil && ctx.Err() == nil {
				f.log.Warn("renew the fencing deadline", "handler", name, "error", err)
			}
		}
	}
}

// renew sends one renewal to the handler's mvmd, above the last number it
// applied, and records its outcome.
func (f *Fencer) renew(ctx context.Context, name string) error {
	h := f.fences[name]
	err := f.send(ctx, name, h)
	h.failing = err != nil
	return err
}

func (f *Fencer) send(ctx context.Context, name string, h *fence) error {
	runtime := f.runtimes[name]
	ctx, cancel := context.WithTimeout(ctx, f.period)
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
		return fmt.Errorf("renewal %d was not applied: the handler's mvmd last applied %d", h.number, applied)
	}
	now := f.now()
	switch {
	case h.acked.IsZero():
		f.log.Info("armed the fencing deadline", "handler", name, "length", f.length, "renewal", h.number)
	case now.Sub(h.acked) >= f.length:
		f.log.Warn("the fencing deadline passed before this renewal armed it again: the handler's mvmd stopped its Machines at the expiry", "handler", name, "last_renewed", h.acked, "length", f.length)
	}
	h.acked = now
	return nil
}
