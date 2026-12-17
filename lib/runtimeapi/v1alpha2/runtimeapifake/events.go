package runtimeapifake

import (
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// emit appends an event under the next sequence number and wakes every stream. s.mu is held.
func (s *Server) emit(machineID string, ev *v1alpha2.WatchEventsResponse) {
	ev.Sequence = uint64(len(s.events)) + 1
	ev.MachineId = machineID
	s.events = append(s.events, ev)
	close(s.appended)
	s.appended = make(chan struct{})
}

func (s *Server) emitState(id string, state v1alpha2.MachineState) {
	s.emit(id, &v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_StateChanged{StateChanged: &v1alpha2.StateChanged{State: state}}})
}

func (s *Server) emitDeadline(id string, kind v1alpha2.DeadlineEvent_Kind) {
	s.emit(id, &v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_Deadline{Deadline: &v1alpha2.DeadlineEvent{Kind: kind}}})
}

// WatchEvents implements v1alpha2.RuntimeServiceServer. The fake keeps every event it emitted, so
// the only sequence it answers with "resync required" is one ahead of what it has emitted.
func (s *Server) WatchEvents(req *v1alpha2.WatchEventsRequest, stream v1alpha2.RuntimeService_WatchEventsServer) error {
	next := req.GetAfterSequence()
	s.mu.Lock()
	ahead := next > uint64(len(s.events))
	s.mu.Unlock()
	if ahead {
		return stream.Send(&v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_ResyncRequired{ResyncRequired: &v1alpha2.ResyncRequired{}}})
	}
	for {
		s.mu.Lock()
		held := s.events[next:]
		wake := s.appended
		s.mu.Unlock()
		for _, ev := range held {
			if err := stream.Send(ev); err != nil {
				return err
			}
			next++
		}
		select {
		case <-wake:
		case <-s.stopped:
			return nil
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}
