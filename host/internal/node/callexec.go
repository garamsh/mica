package node

import (
	"context"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// signalGrace bounds the signal that ends a node API command nobody reads any
// more, since the call's own context has ended by then.
const signalGrace = 5 * time.Second

// callExec is a node API exec or terminal whose command may still run.
type callExec struct {
	// Sandbox is the id of the sandbox whose VM runs it, and Container the name
	// in the Machine of the container it runs in.
	Sandbox   string `json:"sandbox"`
	Container string `json:"container,omitempty"`
	// Signal ends the command once its caller is gone.
	Signal int32 `json:"signal"`
}

// holdCallExec records a node API command before it is started, so one its call
// leaves behind is ended, by the next node agent too.
func (s *Shim) holdCallExec(execID string, e callExec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.recs.CallExecs == nil {
		s.recs.CallExecs = map[string]callExec{}
	}
	s.recs.CallExecs[execID] = e
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// dropCallExec forgets a node API command that has ended or never started.
func (s *Shim) dropCallExec(execID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.recs.CallExecs, execID)
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// signalCallWith has a node API command ended by signal instead of the one it
// was held with.
func (s *Shim) signalCallWith(execID string, signal int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, held := s.recs.CallExecs[execID]; held {
		e.Signal = signal
		s.recs.CallExecs[execID] = e
	}
}

// EndCalls ends the commands of the node API's calls in progress, as when their
// callers leave, for the node agent's stop: nothing would read them after it. A
// call whose client still reads answers its command's exit.
func (s *Shim) EndCalls() {
	s.mu.Lock()
	var ids []string
	for id := range s.recs.CallExecs {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { s.signalCallExec(context.Background(), id) })
	}
	wg.Wait()
}

// signalCallExec sends a node API command the signal that ends it, and reports
// whether the command needs none any more.
func (s *Shim) signalCallExec(ctx context.Context, execID string) bool {
	s.mu.Lock()
	e, held := s.recs.CallExecs[execID]
	sandbox := s.recs.Containers[e.Sandbox]
	if !held || sandbox == nil {
		s.mu.Unlock()
		return true
	}
	runtime, machineID := s.runtimes[sandbox.Handler], sandbox.MachineID
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, signalGrace)
	defer cancel()
	_, err := runtime.SignalExec(ctx, &v1alpha2.SignalExecRequest{MachineId: machineID, Container: e.Container, ExecId: execID, Signal: e.Signal})
	switch v1alpha2.KindOf(err) {
	case v1alpha2.OutcomeKind_OUTCOME_KIND_SUCCESS, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
		return true
	case v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED:
		// It ended, or its VM does not run, which a read of its output tells.
		return false
	}
	s.log.Warn("end a node API command nobody reads", "exec", execID, "error", err)
	return false
}

// endCallExec ends a node API command whose output nobody reads any more, and
// then takes and drops what it still writes, so one that outlives its signal
// does not wait for a reader. It forgets the command once it has ended; one the
// node agent's stop leaves is ended by the next node agent.
func (s *Shim) endCallExec(execID string) {
	signalled := s.signalCallExec(context.Background(), execID)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drainCallExec(execID, signalled)
}

// drainCallExec is endCallExec's part that outlives the call. The caller holds
// s.mu.
func (s *Shim) drainCallExec(execID string, signalled bool) {
	if s.ctx.Err() != nil {
		return
	}
	s.wg.Go(func() {
		var after uint64
		for {
			if !signalled {
				signalled = s.signalCallExec(s.ctx, execID)
			}
			ctx, cancel := s.ctx, context.CancelFunc(func() {})
			if !signalled {
				// The command may run on, unsignalled, once its VM does.
				ctx, cancel = context.WithTimeout(s.ctx, signalGrace)
			}
			ended := s.callExecEnded(ctx, execID, &after)
			cancel()
			if ended {
				s.dropCallExec(execID)
				return
			}
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(s.watchInterval):
			}
		}
	})
}

// callExecEnded reads a node API command's output from after, dropping it, and
// reports whether the command has ended or is gone with its VM. It answers
// false when the read failed and is to be made again.
func (s *Shim) callExecEnded(ctx context.Context, execID string, after *uint64) bool {
	s.mu.Lock()
	e, held := s.recs.CallExecs[execID]
	sandbox := s.recs.Containers[e.Sandbox]
	if !held || sandbox == nil || sandbox.Proc.Status == statusStopped {
		s.mu.Unlock()
		return true
	}
	runtime, machineID := s.runtimes[sandbox.Handler], sandbox.MachineID
	epoch := s.restarts[machineID]
	away := sandbox.Disk != nil || epoch%2 != 0
	s.mu.Unlock()
	if away {
		return false
	}
	_, err := v1alpha2.ReadContainerOutput(ctx, runtime, machineID, e.Container, execID, *after, func(chunk *v1alpha2.OutputChunk) error {
		*after = chunk.GetOffset() + uint64(len(chunk.GetData()))
		return nil
	})
	if earliest, gone := v1alpha2.EarliestOffset(err); gone {
		*after = earliest
		return false
	}
	return err == nil || v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND && !s.movedOn(e.Sandbox, machineID, epoch)
}
