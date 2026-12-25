package task

import (
	"context"
	"slices"
	"time"

	"github.com/containerd/log"
)

// answerWait bounds how long a Delete is held for the Waits on its container.
// The node agent has recorded every exit by then, so each is a round trip
// away; it stays well within the 10 s containerd gives a container's end.
const answerWait = 2 * time.Second

// keepWait records a Wait on a container or an exec of it by its call's
// context. ttrpc ends that context once the connection's writer has taken the
// answer, which the return of the handler comes before.
func (s *Service) keepWait(ctx context.Context, containerID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.containers[containerID]; !ok {
		return
	}
	pending := slices.DeleteFunc(s.waits[containerID], func(w context.Context) bool { return w.Err() != nil })
	s.waits[containerID] = append(pending, ctx)
}

// awaitWaits returns once each Wait on a deleted container is answered, the
// caller gives up, or answerWait has passed. The container stays counted
// meanwhile, so that a Shutdown does not cut the answers off.
func (s *Service) awaitWaits(ctx context.Context, containerID string) {
	s.mu.Lock()
	pending := slices.Clone(s.waits[containerID])
	s.mu.Unlock()
	timeout := time.NewTimer(answerWait)
	defer timeout.Stop()
	for _, w := range pending {
		select {
		case <-w.Done():
		case <-ctx.Done():
			return
		case <-timeout.C:
			log.G(ctx).WithField("id", containerID).Warn("the container is deleted with a Wait on it not answered")
			return
		}
	}
}
