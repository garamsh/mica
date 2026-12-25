package image

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/daemon/internal/machine"
)

// leftovers are the conversions whose VMM did not end, and the staging areas
// kept for them. Each area's output is lent to a user that a VMM still runs as,
// which stays held under the area's ID. Which area of an earlier micad belongs
// to which conversion is not known, so all are kept until every VMM has ended.
type leftovers struct {
	conversions []machine.MachineID
	staging     []Staging
}

const (
	// leftEvery is how often Watch tries to end the converters that are left.
	leftEvery = 10 * time.Second
	// leftWait bounds one such try. A pull of an image whose converter is left
	// waits for it.
	leftWait = time.Second
)

// Watch implements Service.
func (s *service) Watch(ctx context.Context) {
	tick := time.NewTicker(leftEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.endLeft(ctx)
		}
	}
}

// endLeft tries once to end the converters that are left.
func (s *service) endLeft(ctx context.Context) {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	ending, cancel := context.WithTimeout(ctx, leftWait)
	defer cancel()
	s.left.conversions = slices.DeleteFunc(s.left.conversions, func(id machine.MachineID) bool {
		return s.supervisor.Terminate(ending, id) == nil
	})
	s.releaseLeft(ctx)
}

// releaseLeft removes the kept staging areas and releases their users once no
// converter is left. An area that cannot be removed is kept for the next try.
// The caller holds leftMu.
func (s *service) releaseLeft(ctx context.Context) {
	if len(s.left.conversions) > 0 {
		return
	}
	s.left.staging = slices.DeleteFunc(s.left.staging, func(staging Staging) bool {
		if err := s.store.Discard(ctx, staging); err != nil {
			slog.Warn("the staging area of a conversion that has ended is not removed", "staging", staging.ID, "error", err)
			return false
		}
		s.uids.ReleaseConversion(staging.ID)
		return true
	})
}

// endEarlier ends the converter an earlier pull of the image left. One that
// Watch may be ending is ended under its lock, so that Watch never ends the
// converter this pull starts under the same identifier.
func (s *service) endEarlier(ctx context.Context, id machine.MachineID) error {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	if !slices.Contains(s.left.conversions, id) {
		return s.supervisor.Terminate(ctx, id)
	}
	if err := s.supervisor.Terminate(ctx, id); err != nil {
		return err
	}
	s.left.conversions = slices.DeleteFunc(s.left.conversions, func(left machine.MachineID) bool { return left == id })
	s.releaseLeft(ctx)
	return nil
}

// leave keeps the staging area of a conversion whose VMM did not end.
func (s *service) leave(id machine.MachineID, staging Staging) {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	s.left.conversions = append(s.left.conversions, id)
	s.left.staging = append(s.left.staging, staging)
}

// isLeft states whether the staging area is kept for a VMM that did not end.
func (s *service) isLeft(staging Staging) bool {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	return slices.Contains(s.left.staging, staging)
}

// endPrevious ends the conversions of a micad that is gone, waiting no longer
// than endBy, and returns the staging areas to keep. A VMM can outlive micad and
// its own supervisor, so every conversion the supervision has state of is
// looked at, not only those with a supervisor.
func (s *service) endPrevious(ctx context.Context, endBy time.Time) ([]Staging, error) {
	ids, err := s.supervisor.ListState(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the conversions of a previous micad: %w", err)
	}
	ending, cancel := context.WithDeadline(ctx, endBy)
	defer cancel()
	failures := make([]error, len(ids))
	var ends sync.WaitGroup
	for i, id := range ids {
		ends.Go(func() {
			if failures[i] = s.supervisor.Terminate(ending, id); failures[i] == nil {
				// Best effort: the next start looks at what stays again.
				_ = s.supervisor.RemoveState(ending, id)
			}
		})
	}
	ends.Wait()

	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	for i, id := range ids {
		if failures[i] != nil {
			slog.Warn("a converter of a previous micad has not ended; micad goes on to end it", "conversion", id, "error", failures[i])
			s.left.conversions = append(s.left.conversions, id)
		}
	}
	if len(s.left.conversions) == 0 {
		return nil, nil
	}
	lent, err := s.store.LentOutputs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the outputs that converters hold: %w", err)
	}
	for _, l := range lent {
		s.uids.HoldConversion(l.Staging.ID, l.UID)
		s.left.staging = append(s.left.staging, l.Staging)
	}
	return s.left.staging, nil
}
