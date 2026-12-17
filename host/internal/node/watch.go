package node

import (
	"context"
	"errors"
	"io"
	"os"
	"time"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// watch looks at a running container's VM every s.watchInterval until it is
// stopped, faulted or gone, and then records the container's process as
// stopped. The caller holds s.mu.
func (s *Shim) watch(containerID string) {
	c := s.recs.Containers[containerID]
	runtime, machineID := s.runtimes[c.Handler], c.MachineID
	done := s.done[procKey{containerID, ""}]
	s.wg.Go(func() {
		ticker := time.NewTicker(s.watchInterval)
		defer ticker.Stop()
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
			}
			m, err := runtime.InspectMachine(s.ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
			var exitStatus uint32
			switch {
			case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
				exitStatus = exitVMFaulted
			case err != nil:
				// mvmd is away; the VM is looked at again on the next tick.
				continue
			case m.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_STOPPED:
				exitStatus = exitVMStopped
			case m.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED:
				exitStatus = exitVMFaulted
			default:
				continue
			}
			s.mu.Lock()
			if cur, ok := s.recs.Containers[containerID]; ok && cur.Proc.Status == statusRunning {
				if cur.Proc.Signalled != 0 {
					exitStatus = signalExitOffset + cur.Proc.Signalled
				}
				s.stop(containerID, "", cur.Proc, exitStatus)
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
			s.mu.Unlock()
			return
		}
	})
}

// relay copies a running exec's input from its stdin path to mvmd and its
// output from mvmd to its stdout and stderr paths, from where an earlier
// relay stopped, and records its exit once mvmd answers it. The caller holds
// s.mu.
func (s *Shim) relay(containerID, execID string) {
	c := s.recs.Containers[containerID]
	p := c.Execs[execID]
	runtime, machineID, runtimeExecID := s.runtimes[c.Handler], c.MachineID, p.RuntimeExecID
	streams := p.Stdio
	after, inputAt := p.Relayed, p.InputWritten
	ctx, cancel := context.WithCancel(s.ctx)
	if streams.Stdin != "" {
		s.wg.Go(func() {
			s.relayInput(ctx, runtime, containerID, execID, machineID, runtimeExecID, streams.Stdin, inputAt)
		})
	}
	s.wg.Go(func() {
		defer cancel()
		record, err := s.relayOutput(ctx, runtime, containerID, execID, machineID, runtimeExecID, streams, after)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				s.log.Warn("relay exec output", "machine", machineID, "exec", runtimeExecID, "error", err)
			}
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cur, ok := s.recs.Containers[containerID]; ok {
			if e, ok := cur.Execs[execID]; ok {
				s.stop(containerID, execID, e, execExitStatus(record))
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
		}
	})
}

// execExitStatus answers the shim API's exit status of an ended exec.
func execExitStatus(r *v1alpha2.ExecRecord) uint32 {
	switch {
	case r.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED:
		return exitNotStarted
	case r.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		return exitCutShort
	case r.GetTermSignal() != 0:
		return signalExitOffset + uint32(r.GetTermSignal())
	default:
		return uint32(r.GetExitCode())
	}
}

func openOutput(path string) (*os.File, error) {
	if path == "" {
		return nil, nil
	}
	return os.OpenFile(path, os.O_WRONLY, 0)
}

func (s *Shim) relayOutput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, containerID, execID, machineID, runtimeExecID string, streams stdio, after uint64) (*v1alpha2.ExecRecord, error) {
	stdout, err := openOutput(streams.Stdout)
	if err != nil {
		return nil, err
	}
	if stdout != nil {
		defer stdout.Close()
	}
	stderr, err := openOutput(streams.Stderr)
	if err != nil {
		return nil, err
	}
	if stderr != nil {
		defer stderr.Close()
	}
	return v1alpha2.ReadExecOutput(ctx, runtime, machineID, runtimeExecID, after, func(chunk *v1alpha2.OutputChunk) error {
		dst := stdout
		if chunk.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
			dst = stderr
		}
		if dst != nil {
			if _, err := dst.Write(chunk.GetData()); err != nil {
				return err
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cur, ok := s.recs.Containers[containerID]; ok {
			if e, ok := cur.Execs[execID]; ok {
				e.Relayed = chunk.GetOffset() + uint64(len(chunk.GetData()))
				return s.save()
			}
		}
		return nil
	})
}

func (s *Shim) relayInput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, containerID, execID, machineID, runtimeExecID, path string, offset uint64) {
	in, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		s.log.Warn("open exec input", "exec", runtimeExecID, "error", err)
		return
	}
	defer in.Close()
	go func() {
		<-ctx.Done()
		_ = in.Close()
	}()
	buf := make([]byte, 32<<10)
	for {
		n, readErr := in.Read(buf)
		closing := errors.Is(readErr, io.EOF)
		if readErr != nil && !closing {
			return
		}
		if n == 0 && !closing {
			continue
		}
		req := &v1alpha2.WriteExecInputRequest{MachineId: machineID, ExecId: runtimeExecID, Offset: offset, Data: buf[:n], Close: closing}
		if _, err := runtime.WriteExecInput(ctx, req); err != nil {
			if ctx.Err() == nil {
				s.log.Warn("write exec input", "exec", runtimeExecID, "error", err)
			}
			return
		}
		offset += uint64(n)
		s.mu.Lock()
		if cur, ok := s.recs.Containers[containerID]; ok {
			if e, ok := cur.Execs[execID]; ok {
				e.InputWritten = offset
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
		}
		s.mu.Unlock()
		if closing {
			return
		}
	}
}
