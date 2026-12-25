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
	// ending has each conversion that is being ended, with the channel that is
	// closed once the try is over.
	ending map[machine.MachineID]chan struct{}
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
	ending, cancel := context.WithTimeout(ctx, leftWait)
	defer cancel()
	s.leftMu.Lock()
	ids := slices.Clone(s.left.conversions)
	s.leftMu.Unlock()
	var ends sync.WaitGroup
	for _, id := range ids {
		ends.Go(func() {
			// One a pull has ended meanwhile may run again, as that pull's.
			if left, err := s.takeEnd(ending, id); err == nil {
				if left {
					err = s.supervisor.Terminate(ending, id)
				}
				s.endOver(id, left && err == nil)
			}
		})
	}
	ends.Wait()
	s.releaseLeft(ctx)
}

// endEarlier ends the converter an earlier pull of the image left.
func (s *service) endEarlier(ctx context.Context, id machine.MachineID) error {
	left, err := s.takeEnd(ctx, id)
	if err != nil {
		return err
	}
	err = s.supervisor.Terminate(ctx, id)
	s.endOver(id, err == nil)
	if left && err == nil {
		s.releaseLeft(ctx)
	}
	return err
}

// takeEnd makes the caller the one that ends the conversion, until endOver, and
// says whether it is left. It waits for another that does until ctx ends, so
// that Watch never ends the converter a pull starts under the same identifier.
func (s *service) takeEnd(ctx context.Context, id machine.MachineID) (left bool, err error) {
	for {
		s.leftMu.Lock()
		over, busy := s.left.ending[id]
		if !busy {
			if s.left.ending == nil {
				s.left.ending = make(map[machine.MachineID]chan struct{})
			}
			s.left.ending[id] = make(chan struct{})
			left = slices.Contains(s.left.conversions, id)
			s.leftMu.Unlock()
			return left, nil
		}
		s.leftMu.Unlock()
		select {
		case <-over:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// endOver ends what takeEnd began. ended is whether the converter has ended.
func (s *service) endOver(id machine.MachineID, ended bool) {
	s.leftMu.Lock()
	defer s.leftMu.Unlock()
	if ended {
		s.left.conversions = slices.DeleteFunc(s.left.conversions, func(left machine.MachineID) bool { return left == id })
	}
	close(s.left.ending[id])
	delete(s.left.ending, id)
}

// releaseLeft removes the kept staging areas and releases their users once no
// converter is left. An area that cannot be removed is kept for the next try.
func (s *service) releaseLeft(ctx context.Context) {
	s.leftMu.Lock()
	if len(s.left.conversions) > 0 {
		s.leftMu.Unlock()
		return
	}
	staging := s.left.staging
	s.left.staging = nil
	s.leftMu.Unlock()
	for _, area := range staging {
		if err := s.store.Discard(ctx, area); err != nil {
			slog.Warn("the staging area of a conversion that has ended is not removed", "staging", area.ID, "error", err)
			s.leftMu.Lock()
			s.left.staging = append(s.left.staging, area)
			s.leftMu.Unlock()
			continue
		}
		s.uids.ReleaseConversion(area.ID)
	}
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
