package image

import (
	"context"
	"errors"

	"github.com/garamsh/mica/daemon/internal/machine"
)

func (s *service) Sweep(ctx context.Context) error {
	if err := s.store.Sweep(ctx); err != nil {
		return machine.NewError(machine.ErrFailed, "sweep the image cache: %v", err)
	}
	// A record whose image was removed, or whose pull failed, says nothing
	// about the next pull, which records anew. An image the cache cannot say
	// is absent keeps its record.
	gone := func(d machine.ImageDigest) bool {
		_, err := s.store.Locate(ctx, d)
		return errors.Is(err, machine.ErrImageAbsent)
	}
	if err := s.provenance.Forget(ctx, gone); err != nil {
		return machine.NewError(machine.ErrFailed, "sweep the image pull record: %v", err)
	}
	return nil
}
