package runtimeapifake

import (
	"slices"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// emit appends an event under the next sequence number, drops the oldest past the retention, and
// wakes every stream. s.mu is held.
func (s *Server) emit(machineID string, ev *v1alpha2.WatchEventsResponse) {
	ev.Sequence = s.dropped + uint64(len(s.events)) + 1
	ev.MachineId = machineID
	s.events = append(s.events, ev)
	if len(s.events) > s.eventRetention {
		s.events = slices.Delete(s.events, 0, 1)
		s.dropped++
	}
	close(s.appended)
	s.appended = make(chan struct{})
}

func (s *Server) emitState(id string, state v1alpha2.MachineState) {
	s.emit(id, &v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_StateChanged{StateChanged: &v1alpha2.StateChanged{State: state}}})
}

func (s *Server) emitDeadline(id string, kind v1alpha2.DeadlineEvent_Kind) {
	s.emit(id, &v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_Deadline{Deadline: &v1alpha2.DeadlineEvent{Kind: kind}}})
}

// WatchEvents implements v1alpha2.RuntimeServiceServer. It answers "resync required" for a
// sequence ahead of what the fake has emitted and for one whose next event it no longer holds,
// when the stream starts or once it falls behind. Zero starts at the oldest event held.
func (s *Server) WatchEvents(req *v1alpha2.WatchEventsRequest, stream v1alpha2.RuntimeService_WatchEventsServer) error {
	resync := func() error {
		return stream.Send(&v1alpha2.WatchEventsResponse{Event: &v1alpha2.WatchEventsResponse_ResyncRequired{ResyncRequired: &v1alpha2.ResyncRequired{}}})
	}
	next := req.GetAfterSequence()
	s.mu.Lock()
	ahead := next > s.dropped+uint64(len(s.events))
	if next == 0 {
		next = s.dropped
	}
	s.mu.Unlock()
	if ahead {
		return resync()
	}
	for {
		s.mu.Lock()
		if next < s.dropped {
			s.mu.Unlock()
			return resync()
		}
		held := slices.Clone(s.events[next-s.dropped:])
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
