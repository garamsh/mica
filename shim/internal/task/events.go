package task

import (
	"errors"
	"time"

	eventstypes "github.com/containerd/containerd/api/events"
	"github.com/containerd/containerd/v2/core/events"
	"github.com/containerd/containerd/v2/core/runtime"
	"github.com/containerd/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/shim/internal/forward"
)

// retryWait is how long a watch waits before asking again after the node
// agent could not be reached, as while it restarts.
const retryWait = time.Second

// publish raises event in the service's namespace. A failure is logged: the
// call it follows has happened on the node agent either way.
func (s *Service) publish(event events.Event) {
	if err := s.publisher.Publish(s.ctx, runtime.GetTopic(event), event); err != nil {
		log.G(s.ctx).WithError(err).WithField("topic", runtime.GetTopic(event)).Error("publish task event")
	}
}

// serving reports whether fwd is still the service's connection, which
// Shutdown closes.
func (s *Service) serving(fwd *forward.Forwarder) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fwd == fwd
}

// watchExit waits for a started process to exit and raises /tasks/exit, which
// containerd's CRI plugin needs to see a container stop. An answer that the
// process is gone, or the shim shutting down, ends the watch; any other
// failure, such as the node agent restarting, is retried.
func (s *Service) watchExit(fwd *forward.Forwarder, containerID, execID string, pid uint32) {
	defer s.closeStreams(execKey{containerID, execID})
	id := execID
	if id == "" {
		id = containerID
	}
	for {
		exit, err := fwd.Wait(s.ctx, containerID, execID)
		if err == nil {
			s.closeStreams(execKey{containerID, execID})
			s.publish(&eventstypes.TaskExit{
				ContainerID: containerID,
				ID:          id,
				Pid:         pid,
				ExitStatus:  exit.Status,
				ExitedAt:    timestamppb.New(exit.At),
			})
			return
		}
		if errors.Is(err, forward.ErrNotFound) || s.ctx.Err() != nil || !s.serving(fwd) {
			log.G(s.ctx).WithError(err).WithField("id", id).Debug("stop watching for the process's exit")
			return
		}
		log.G(s.ctx).WithError(err).WithField("id", id).Warn("wait for the process's exit; asking again")
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(retryWait):
		}
	}
}
