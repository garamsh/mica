package node

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
)

// entrypointExec is the runtime API's exec identifier of a Machine's
// entrypoint, a container's own process (runtime-api.md, RA-119).
const entrypointExec = "entrypoint"

// relayGrace bounds how long a container's exit waits, once its VM is seen
// stopped, for the relay of its output to reach the end mvmd holds, so the
// output is in its stdio paths before the exit is answered.
const relayGrace = 5 * time.Second

// watch relays a running container's own output to its stdio paths and looks
// at its VM every s.watchInterval until it is stopped, faulted or gone, and
// then records the container's process as ended with the exit mvmd recorded
// for its entrypoint. A VM that sleeps on the node's disk, or whose Machine
// was ended for it, has not ended: the VM is looked at again under the
// Machine the records name. The caller holds s.mu.
func (s *Shim) watch(containerID string) {
	c := s.recs.Containers[containerID]
	runtime := s.runtimes[c.Handler]
	done := s.done[procKey{containerID, ""}]
	relayed := make(chan struct{})
	s.relayEntrypoint(containerID, done, relayed)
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
			machineID, epoch, awake := s.awakeMachine(containerID)
			if !awake {
				continue
			}
			m, err := runtime.InspectMachine(s.ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
			var exitStatus uint32
			var faulted string
			switch {
			case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
				exitStatus, faulted = exitVMFaulted, "mvmd holds no such Machine"
			case err != nil:
				// mvmd is away; the VM is looked at again on the next tick.
				continue
			case m.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_STOPPED:
				exitStatus, faulted = stoppedExit(m.GetMachine())
			case m.GetMachine().GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED:
				exitStatus, faulted = exitVMFaulted, "the Machine is faulted: "+m.GetMachine().GetLastFailureReason()
			default:
				continue
			}
			if s.movedOn(containerID, machineID, epoch) {
				continue
			}
			select {
			case <-relayed:
			case <-time.After(relayGrace):
			case <-s.ctx.Done():
				return
			}
			s.mu.Lock()
			if cur, ok := s.recs.Containers[containerID]; ok && cur.Proc.Status == statusRunning && cur.Disk == nil && cur.MachineID == machineID {
				if cur.Proc.Signalled != 0 {
					exitStatus = signalExitOffset + cur.Proc.Signalled
				} else if exitStatus == exitVMFaulted {
					// Nothing the workload chose: the cause is only here.
					s.log.Warn("container ended with no exit of its own", "container", containerID, "machine", machineID, "exit_status", exitStatus, "reason", faulted)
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

// awakeMachine answers the Machine the records name for a container's VM,
// and false while the VM sleeps on the node's disk or the container is gone.
func (s *Shim) awakeMachine(containerID string) (string, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[containerID]
	if !ok || c.Disk != nil {
		return "", 0, false
	}
	epoch := s.restarts[c.MachineID]
	return c.MachineID, epoch, epoch%2 == 0
}

// movedOn answers whether a container's VM is no longer machineID's: it
// sleeps on the node's disk, or a restore made it another Machine. A
// Machine ended for the disk depth is such a one, and its end is not the
// container's. So is a Machine the node agent restarts or restarted since
// epoch, the count of its restarts read before it was looked at.
func (s *Shim) movedOn(containerID, machineID string, epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[containerID]
	return ok && (c.Disk != nil || c.MachineID != machineID || s.restarts[machineID] != epoch)
}

// stoppedExit answers the shim API's exit status of a container whose VM is
// stopped: its entrypoint's, as mvmd recorded it when the VM ended on its own
// (runtime-api.md, RA-162). A VM stopped with no such record, which was
// killed, crashed or stopped by a call this node agent did not make, is
// exitVMFaulted, since nothing says the workload succeeded; the second value
// then says why.
func stoppedExit(m *v1alpha2.Machine) (uint32, string) {
	end := m.GetEntrypointEnd()
	switch {
	case end == nil:
		return exitVMFaulted, "the Machine stopped with no end of its entrypoint"
	case end.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		return exitVMFaulted, "the entrypoint was cut short: " + end.GetReason()
	default:
		return execExitStatus(end), ""
	}
}

// relayEntrypoint copies a running container's own output, its VM's
// entrypoint's, to its stdout and stderr paths from where an earlier relay
// stopped, until mvmd answers the entrypoint's record, the VM is gone or the
// container's process ends, and then closes relayed. A VM that is not running
// for a while, such as one that sleeps, is read again on the next tick; one
// restored from the node's disk is read under its new Machine, from the
// same offset, since its guest keeps the output. The caller holds s.mu.
func (s *Shim) relayEntrypoint(containerID string, done <-chan struct{}, relayed chan<- struct{}) {
	c := s.recs.Containers[containerID]
	runtime, streams := s.runtimes[c.Handler], c.Proc.Stdio
	ctx, cancel := context.WithCancel(s.ctx)
	s.wg.Go(func() {
		select {
		case <-done:
		case <-ctx.Done():
		}
		cancel()
	})
	s.wg.Go(func() {
		defer close(relayed)
		defer cancel()
		for {
			s.mu.Lock()
			cur, ok := s.recs.Containers[containerID]
			var after uint64
			var machineID string
			var epoch uint64
			onDisk := false
			if ok {
				after, machineID, onDisk = cur.Proc.Relayed, cur.MachineID, cur.Disk != nil
				epoch = s.restarts[machineID]
			}
			s.mu.Unlock()
			if !ok {
				return
			}
			var err error
			if !onDisk {
				_, err = s.relayOutput(ctx, runtime, containerID, "", machineID, entrypointExec, streams, after)
				if ctx.Err() != nil {
					return
				}
				if earliest, gone := v1alpha2.EarliestOffset(err); gone {
					if err := s.setRelayed(containerID, "", earliest); err != nil {
						s.log.Warn("record the relayed output", "container", containerID, "error", err)
					}
					continue
				}
				if !s.movedOn(containerID, machineID, epoch) {
					if err == nil {
						return
					}
					if v1alpha2.KindOf(err) != v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
						s.log.Warn("relay container output", "machine", machineID, "error", err)
						return
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(s.watchInterval):
			}
		}
	})
}

// setRelayed records how much of a process's output its stdio paths hold. A
// process that is no longer held is left as it is.
func (s *Shim) setRelayed(containerID, execID string, offset uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.recs.Containers[containerID]
	if !ok {
		return nil
	}
	p := cur.Proc
	if execID != "" {
		if p, ok = cur.Execs[execID]; !ok {
			return nil
		}
	}
	p.Relayed = offset
	return s.save()
}

// relay copies a running exec's input from its stdin path to mvmd and its
// output from mvmd to its stdout and stderr paths, from where an earlier
// relay stopped, and records its exit once mvmd answers it. The exec is a
// use of its VM while it is relayed. The caller holds s.mu.
func (s *Shim) relay(containerID, execID string) {
	c := s.recs.Containers[containerID]
	p := c.Execs[execID]
	runtime, machineID, runtimeExecID := s.runtimes[c.Handler], c.MachineID, p.RuntimeExecID
	streams := p.Stdio
	after, inputAt := p.Relayed, p.InputWritten
	ctx, cancel := context.WithCancel(s.ctx)
	used := s.sleep.use(containerID)
	if streams.Stdin != "" {
		s.wg.Go(func() {
			s.relayInput(ctx, runtime, containerID, execID, machineID, runtimeExecID, streams.Stdin, inputAt)
		})
	}
	s.wg.Go(func() {
		defer cancel()
		defer used()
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
		return s.setRelayed(containerID, execID, chunk.GetOffset()+uint64(len(chunk.GetData())))
	})
}

func (s *Shim) relayInput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, containerID, execID, machineID, runtimeExecID, path string, offset uint64) {
	in, err := openInput(ctx, path)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("open exec input", "exec", runtimeExecID, "error", err)
		}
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

// openInput opens a stdin path for reading once a writer has opened it, and
// answers ctx's error when ctx ends first. The open does not block: a FIFO's
// read end opened without waiting leaves no open to release, and its first
// writer is waited for on the runtime's poller, which closing the file at
// ctx's end wakes.
func openInput(ctx context.Context, path string) (*os.File, error) {
	in, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	err = awaitWriter(in)
	if !stop() {
		return nil, ctx.Err()
	}
	if err != nil {
		_ = in.Close()
		return nil, err
	}
	return in, nil
}

// awaitWriter waits until in, a FIFO's read end opened without blocking, has
// input to read or has had its writers come and go. Before its first writer
// a read answers the end of input at once, which is not the writer's close.
// A file that is not a FIFO is ready at once.
func awaitWriter(in *os.File) error {
	raw, err := in.SyscallConn()
	if err != nil {
		return err
	}
	var pollErr error
	err = raw.Read(func(fd uintptr) bool {
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		for {
			var n int
			n, pollErr = unix.Poll(fds, 0)
			if !errors.Is(pollErr, unix.EINTR) {
				return pollErr != nil || n > 0
			}
		}
	})
	return cmp.Or(err, pollErr)
}
