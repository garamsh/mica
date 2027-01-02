package node

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// entrypointExec is the runtime API's exec identifier of a Machine's
// entrypoint, a container's own process (runtime-api.md, RA-119).
const entrypointExec = "entrypoint"

// relayGrace bounds how long a container's exit waits, once its VM is seen
// stopped, for the relay of its output to reach the end micad holds, so the
// output is in its stdio paths before the exit is answered.
const relayGrace = 5 * time.Second

// readerGrace bounds how long an exec's relay waits for a reader of its stdout
// and stderr paths before it goes on without one. A container's relay waits as
// long as the container runs, since its end does not depend on the relay.
const (
	readerGrace = 5 * time.Second
	readerPoll  = 50 * time.Millisecond
)

// watch looks at a running sandbox's VM every s.watchInterval until it is
// stopped, faulted or gone, records the end of each container the Machine
// reports ended, and then records the sandbox's process as ended and every
// container the VM took with it. A VM that sleeps on the node's disk, or
// whose Machine was ended for it, has not ended: the VM is looked at again
// under the Machine the records name. The caller holds s.mu.
func (s *Shim) watch(sandboxID string) {
	c := s.recs.Containers[sandboxID]
	runtime := s.runtimes[c.Handler]
	done := s.done[procKey{sandboxID, ""}]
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
			machineID, epoch, awake := s.awakeMachine(sandboxID)
			if !awake {
				continue
			}
			resp, err := runtime.InspectMachine(s.ctx, &v1alpha2.InspectMachineRequest{MachineId: machineID})
			m := resp.GetMachine()
			var exitStatus uint32
			var faulted string
			switch {
			case v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
				exitStatus, faulted = exitVMFaulted, "micad holds no such Machine"
			case err != nil:
				// micad is away; the VM is looked at again on the next tick.
				continue
			case m.GetState() == v1alpha2.MachineState_MACHINE_STATE_STOPPED:
				exitStatus, faulted = exitVMFaulted, "the Machine stopped by a call this node agent did not make"
			case m.GetState() == v1alpha2.MachineState_MACHINE_STATE_FAULTED:
				exitStatus, faulted = exitVMFaulted, "the Machine is faulted: "+m.GetLastFailureReason()
			default:
				s.settle(sandboxID, machineID, epoch, m)
				continue
			}
			if s.movedOn(sandboxID, machineID, epoch) {
				continue
			}
			s.settle(sandboxID, machineID, epoch, m)
			s.mu.Lock()
			if cur, ok := s.recs.Containers[sandboxID]; ok && cur.Proc.Status == statusRunning && cur.Disk == nil && cur.MachineID == machineID {
				if cur.Proc.Signalled != 0 {
					exitStatus = signalExitOffset + cur.Proc.Signalled
				} else if exitStatus == exitVMFaulted {
					// Nothing the workload chose: the cause is only here.
					s.log.Warn("sandbox ended with no exit of its own", "sandbox", sandboxID, "machine", machineID, "exit_status", exitStatus, "reason", faulted)
				}
				for _, ctr := range s.recs.containersOf(sandboxID) {
					if ctr.Proc.Status != statusRunning {
						continue
					}
					if cur.Proc.Signalled != 0 {
						// The sandbox's stop ended it.
						s.stop(ctr.ID, "", ctr.Proc, exitSandboxStopped)
						continue
					}
					s.log.Warn("container ended with no exit of its own", "container", ctr.ID, "machine", machineID, "exit_status", exitVMFaulted, "reason", faulted)
					s.stopWithVM(ctr)
				}
				s.stop(sandboxID, "", cur.Proc, exitStatus)
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
			s.mu.Unlock()
			return
		}
	})
}

// settle records the end of each running container of the sandbox whose
// process Machine m, the sandbox's as the machineID of it, reports Exited, with
// the exit it recorded, once the relay of the container's output has reached
// the end micad holds, so the output is in its stdio paths before the exit is
// answered. An end read before the count of the Machine's restarts passed epoch
// may be of a process that has been started again since, and is left.
func (s *Shim) settle(sandboxID, machineID string, epoch uint64, m *v1alpha2.Machine) {
	for _, held := range m.GetContainers() {
		if held.GetState() != v1alpha2.ContainerState_CONTAINER_STATE_EXITED {
			continue
		}
		s.mu.Lock()
		var ended *container
		var relayed chan struct{}
		for _, c := range s.recs.containersOf(sandboxID) {
			if c.Name == held.GetName() && c.Proc.Status == statusRunning && s.busy[procKey{c.ID, ""}] == "" {
				ended, relayed = c, s.relayed[c.ID]
			}
		}
		s.mu.Unlock()
		if ended == nil {
			continue
		}
		if relayed != nil {
			select {
			case <-relayed:
			case <-time.After(relayGrace):
			case <-s.ctx.Done():
				return
			}
		}
		s.mu.Lock()
		if cur, ok := s.recs.Containers[ended.ID]; ok && cur == ended && cur.Proc.Status == statusRunning && s.restarts[machineID] == epoch {
			code, faulted := containerExit(held.GetExit())
			if cur.Proc.Signalled != 0 && faulted != "" {
				code, faulted = signalExitOffset+cur.Proc.Signalled, ""
			}
			// What was told to end has ended, by whatever did it.
			withVM := cur.Proc.Signalled == 0 && endedWithVM(held.GetExit())
			if withVM && faulted == "" {
				faulted = held.GetExit().GetReason()
			}
			if faulted != "" {
				s.log.Warn("container ended with no exit of its own", "container", cur.ID, "machine", machineID, "exit_status", code, "reason", faulted)
			}
			if withVM {
				s.stopWithVM(cur)
			} else {
				s.stop(cur.ID, "", cur.Proc, code)
			}
			if err := s.save(); err != nil {
				s.log.Warn("save records", "error", err)
			}
		}
		s.mu.Unlock()
	}
}

// awakeMachine answers the Machine the records name for a sandbox's VM, and
// false while the VM sleeps on the node's disk or the sandbox is gone.
func (s *Shim) awakeMachine(sandboxID string) (string, uint64, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[sandboxID]
	if !ok || c.Disk != nil || c.Suspended {
		return "", 0, false
	}
	epoch := s.restarts[c.MachineID]
	return c.MachineID, epoch, epoch%2 == 0
}

// movedOn answers whether a sandbox's VM is no longer machineID's: it sleeps
// on the node's disk, or a restore made it another Machine. A Machine ended
// for the disk depth is such a one, and its end is not the sandbox's. So is a
// Machine the node agent restarts or restarted since epoch, the count of its
// restarts read before it was looked at.
func (s *Shim) movedOn(sandboxID, machineID string, epoch uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[sandboxID]
	return ok && (c.Disk != nil || c.Suspended || c.MachineID != machineID || s.restarts[machineID] != epoch)
}

// relayEntrypoint copies a running container's own output, its entrypoint's in
// its Pod's VM, to its stdout and stderr paths from where an earlier relay
// stopped, until micad answers the entrypoint's record, the VM is gone or the
// container's process ends, and then closes the channel settle waits on. The
// caller holds s.mu.
func (s *Shim) relayEntrypoint(containerID string) {
	relayed := make(chan struct{})
	s.relayed[containerID] = relayed
	ctx, cancel := s.processContext(procKey{containerID, ""})
	s.wg.Go(func() {
		defer close(relayed)
		defer cancel()
		// The paths are closed under a blocked write only by the node agent's
		// stop: the container's end leaves its last output to the reader.
		if _, err := s.relayOutput(ctx, s.ctx, containerID, "", false); err != nil && ctx.Err() == nil {
			s.log.Warn("relay container output", "container", containerID, "error", err)
		}
	})
}

// processContext answers a context that ends once the process of k is recorded
// ended or the node agent stops. The caller holds s.mu.
func (s *Shim) processContext(k procKey) (context.Context, context.CancelFunc) {
	done := s.done[k]
	ctx, cancel := context.WithCancel(s.ctx)
	s.wg.Go(func() {
		select {
		case <-done:
		case <-ctx.Done():
		}
		cancel()
	})
	return ctx, cancel
}

// setRelayed records how much of a process's output its stdio paths were given,
// missing bytes of it newly counted as lost. A process that is no longer held
// is left as it is.
func (s *Shim) setRelayed(containerID, execID string, offset, missing uint64) error {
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
	p.Missing += missing
	return s.save()
}

// endExecs records as cut short each exec of c, a container whose process has
// ended, whose relay neither records its exit nor advances for relayGrace, so
// none stays running whatever became of its relay. The caller holds s.mu.
func (s *Shim) endExecs(c *container) {
	for id, p := range c.Execs {
		if p.Status != statusRunning {
			continue
		}
		done := s.done[procKey{c.ID, id}]
		relayed, since := p.Relayed, time.Now()
		s.wg.Go(func() {
			ticker := time.NewTicker(relayGrace / 50)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-s.ctx.Done():
					return
				case <-ticker.C:
				}
				s.mu.Lock()
				if p.Relayed != relayed {
					relayed, since = p.Relayed, time.Now()
				}
				stuck := time.Since(since) >= relayGrace
				if cur, ok := s.recs.Containers[c.ID]; stuck && ok && cur == c && cur.Execs[id] == p && p.Status == statusRunning {
					s.stop(c.ID, id, p, exitCutShort)
					if err := s.save(); err != nil {
						s.log.Warn("save records", "error", err)
					}
				}
				s.mu.Unlock()
				if stuck {
					return
				}
			}
		})
	}
}

// relay copies a running exec's input from its stdin path to micad and its
// output from micad to its stdout and stderr paths, from where an earlier
// relay stopped, and records its exit once micad answers it, or as cut short
// when micad does not hold the exec or its Machine or its streams were not kept
// whole. The exec is a use of its VM while it is relayed. resumed says that an
// earlier node agent relayed it. The caller holds s.mu.
func (s *Shim) relay(containerID, execID string, resumed bool) {
	c := s.recs.Containers[containerID]
	p := c.Execs[execID]
	runtime, machineID, name, runtimeExecID := s.runtimes[c.Handler], s.recs.Containers[c.SandboxID].MachineID, c.Name, p.RuntimeExecID
	streams := p.Stdio
	ctx, cancel := s.processContext(procKey{containerID, execID})
	used := s.sleep.use(c.SandboxID)
	if streams.Stdin != "" && !p.InputClosed {
		// Opened before the exec's start is answered, after which the shim opens
		// its own end: a writer that comes and goes is then seen by this one.
		in := execInput{offset: p.InputWritten, rest: slices.Clone(p.InputRest), resumed: resumed}
		// A first writer may have come and gone while the node agent was away,
		// which a path the shim held does not show.
		kept := p.InputEnded || !resumed || !p.InputAwaited && hasReader(streams.Stdin)
		p.InputAwaited = false
		var err error
		if in.path, err = os.OpenFile(streams.Stdin, os.O_RDONLY|syscall.O_NONBLOCK, 0); err != nil {
			s.log.Warn("open exec input", "exec", runtimeExecID, "error", err)
		} else {
			if !kept && in.writerLeft() && !slices.Contains(p.Notices, noticeInputLeft) {
				p.Notices = append(p.Notices, noticeInputLeft)
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
			s.wg.Go(func() { s.relayInput(ctx, runtime, containerID, execID, machineID, name, runtimeExecID, in) })
		}
	}
	s.wg.Go(func() {
		defer cancel()
		defer used()
		record, err := s.relayOutput(ctx, ctx, containerID, execID, resumed)
		var exitStatus uint32
		switch {
		case ctx.Err() != nil || record == nil && err == nil:
			return
		case err != nil:
			// The runtime does not hold the exec or its Machine.
			s.log.Warn("exec ended with no exit of its own", "exec", runtimeExecID, "error", err)
			exitStatus = exitCutShort
		default:
			exitStatus = execExitStatus(record)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if cur, ok := s.recs.Containers[containerID]; ok {
			if e, ok := cur.Execs[execID]; ok {
				if (e.Missing > 0 || len(e.Notices) > 0) && exitStatus == 0 {
					exitStatus = exitCutShort
				}
				s.stop(containerID, execID, e, exitStatus)
				if err := s.save(); err != nil {
					s.log.Warn("save records", "error", err)
				}
			}
		}
	})
}

// containerExit answers the shim API's exit status of a container micad
// reports Exited with the exit given: its process's. An exit micad does not
// hold, or one cut short, is exitVMFaulted, since nothing says the workload
// succeeded; the second value then says why.
func containerExit(r *v1alpha2.ExecRecord) (uint32, string) {
	switch {
	case r == nil:
		return exitVMFaulted, "micad holds no exit of the container"
	case r.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		return exitVMFaulted, "the container was cut short: " + r.GetReason()
	default:
		return execExitStatus(r), ""
	}
}

// endedWithVM answers whether a container's exit is its VM's end and not its
// own: cut short, or the exit that micad gives a container whose VM ended under
// it, which carries a reason where a process's own exit has none.
func endedWithVM(r *v1alpha2.ExecRecord) bool {
	switch r.GetStatus() {
	case v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		return true
	case v1alpha2.ExecStatus_EXEC_STATUS_EXITED:
		return r.GetExitCode() == exitVMFaulted && r.GetReason() != ""
	default:
		return false
	}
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

// openOutput opens a stdio path for writing. A FIFO with no reader is tried
// again until one opens it or ctx ends, when the open's error is answered, so
// the open never blocks past ctx.
func openOutput(ctx context.Context, path string) (*os.File, error) {
	if path == "" {
		return nil, nil
	}
	for {
		out, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if !errors.Is(err, syscall.ENXIO) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(readerPoll):
		}
	}
}

// openOutputs opens a process's stdout and stderr paths, waiting for a FIFO's
// reader until opening ends, and closes them once closing ends, which wakes a
// write blocked on a reader that does not read. The answered func closes them.
// An exec's path that cannot be opened is left nil, its stream dropped.
func (s *Shim) openOutputs(opening, closing context.Context, execID string, streams stdio) (outs [2]*os.File, release func(), err error) {
	var releases []func()
	release = func() {
		for _, f := range releases {
			f()
		}
	}
	for i, path := range []string{streams.Stdout, streams.Stderr} {
		out, err := openOutput(opening, path)
		switch {
		case err != nil && execID == "":
			release()
			return outs, nil, err
		case err != nil:
			s.log.Warn("drop an exec output stream", "path", path, "exec", execID, "error", err)
		case out != nil:
			stop := context.AfterFunc(closing, func() { _ = out.Close() })
			releases = append(releases, func() {
				stop()
				_ = out.Close()
			})
			outs[i] = out
		}
	}
	return outs, release, nil
}

// relayOutput copies the output of a container, or of its exec execID, from
// micad to its stdout and stderr paths from where its records say, until
// micad answers its record. The paths stay open meanwhile, so their reader
// sees no end while the output is read again: after a failed read, from the
// Machine the records then name, every s.watchInterval. A VM that sleeps on
// the node's disk or restarts is waited for. It answers an error once ctx ends
// or the runtime does not hold the process, and neither record nor error for a
// process the records no longer hold. closing is openOutputs'.
//
// An exec's stream that cannot be written is dropped and its other errors are
// retried, since only its record ends the exec. A container's ends the relay on
// either, so the output its path did not take is not counted as relayed.
//
// Output the runtime no longer holds is passed over with a warning that counts
// it. For an exec somebody reads it is recorded as missing, and its stderr path
// is told so before the exec's end; so is the output of a stream of a resumed
// exec that has no reader now, since the earlier node agent's stop may have
// ended the reader's stream.
func (s *Shim) relayOutput(ctx, closing context.Context, containerID, execID string, resumed bool) (*v1alpha2.ExecRecord, error) {
	s.mu.Lock()
	c, p, err := s.find(containerID, execID)
	if err != nil {
		s.mu.Unlock()
		return nil, nil
	}
	runtime, streams, runtimeExecID := s.runtimes[c.Handler], p.Stdio, p.RuntimeExecID
	s.mu.Unlock()
	opening := ctx
	if execID == "" {
		runtimeExecID = entrypointExec
	} else {
		var cancel context.CancelFunc
		opening, cancel = context.WithTimeout(ctx, readerGrace)
		defer cancel()
	}
	outs, release, err := s.openOutputs(opening, closing, execID, streams)
	if err != nil {
		return nil, err
	}
	defer release()
	var cut [2]bool
	for i, path := range []string{streams.Stdout, streams.Stderr} {
		cut[i] = resumed && path != "" && outs[i] == nil
	}

	var unrecorded, failed bool
	var next uint64
	record := func(offset, missing uint64) error {
		next = offset
		err := s.setRelayed(containerID, execID, offset, missing)
		if err == nil || execID == "" {
			return err
		}
		if !unrecorded {
			s.log.Warn("record the relayed output", "exec", runtimeExecID, "error", err)
			unrecorded = true
		}
		return nil
	}
	sink := func(chunk *v1alpha2.OutputChunk) error {
		i := 0
		if chunk.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
			i = 1
		}
		if outs[i] != nil {
			if n, err := outs[i].Write(chunk.GetData()); err != nil {
				if execID == "" || ctx.Err() != nil {
					// The next relay writes on from what the path took.
					return cmp.Or(record(chunk.GetOffset()+uint64(n), 0), ctx.Err(), err)
				}
				s.log.Warn("drop an exec output stream", "exec", runtimeExecID, "error", err)
				outs[i] = nil
			}
		}
		var missing uint64
		if cut[i] {
			missing = uint64(len(chunk.GetData()))
		}
		return record(chunk.GetOffset()+uint64(len(chunk.GetData())), missing)
	}
	for {
		s.mu.Lock()
		c, p, err := s.find(containerID, execID)
		var sandbox *container
		if err == nil {
			sandbox = s.recs.Containers[c.SandboxID]
		}
		if sandbox == nil {
			s.mu.Unlock()
			return nil, nil
		}
		after, name, sandboxID, machineID := p.Relayed, c.Name, sandbox.ID, sandbox.MachineID
		epoch := s.restarts[machineID]
		away := sandbox.Disk != nil || epoch%2 != 0
		s.mu.Unlock()
		next = after
		if !away {
			ended, err := v1alpha2.ReadContainerOutput(ctx, runtime, machineID, name, runtimeExecID, after, sink)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if earliest, gone := v1alpha2.EarliestOffset(err); gone {
				lost := earliest - min(next, earliest)
				s.log.Warn("output was lost before it was relayed", "container", containerID, "exec", execID, "bytes", lost)
				if execID == "" || outs == [2]*os.File{} && cut == [2]bool{} {
					// A container's exit does not tell of it, and an exec nobody
					// reads has nobody to tell.
					lost = 0
				}
				if err := record(earliest, lost); err != nil {
					s.log.Warn("record the relayed output", "container", containerID, "error", err)
				}
				continue
			}
			// An exec's record stands wherever it was read; anything else a
			// Machine answered that the VM has since left says nothing.
			if err == nil && execID != "" {
				s.tellReader(p, outs)
				return ended, nil
			}
			if !s.movedOn(sandboxID, machineID, epoch) {
				kind := v1alpha2.KindOf(err)
				switch {
				case err == nil:
					return ended, nil
				case kind == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED:
				case execID == "" || kind == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
					return nil, err
				case !failed:
					s.log.Warn("relay exec output", "machine", machineID, "exec", runtimeExecID, "error", err)
					failed = true
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(s.watchInterval):
		}
	}
}

// tellReader writes how many bytes of an exec's output are missing, if any are,
// and its notices to its stderr path, or to the terminal it runs on.
func (s *Shim) tellReader(p *process, outs [2]*os.File) {
	s.mu.Lock()
	lines, out, end := slices.Clone(p.Notices), outs[1], "\n"
	if p.Missing > 0 {
		lines = append(lines, missingOutput(p.Missing))
	}
	if p.Stdio.Terminal {
		out, end = outs[0], "\r\n"
	}
	s.mu.Unlock()
	if out == nil {
		return
	}
	for _, line := range lines {
		if _, err := out.WriteString(line + end); err != nil {
			s.log.Warn("tell an exec's reader of its streams", "line", line, "error", err)
			return
		}
	}
}

// noticeKilled is the notice of an exec whose node agent recorded no stop: it
// was killed, or was of a release that records none.
const noticeKilled = "mica: some of the command's output may be repeated, and some of its input missing: the node agent that relayed them ended without a clean stop, or was of an earlier release"

// noticeInputLeft is the notice of an exec whose input has no writer when it is
// taken up again, where none had come before or no process held its path since:
// what a writer wrote is gone, or it left with more unwritten, or is yet to come.
const noticeInputLeft = "mica: some of the command's input may be missing: it had no writer when the node agent came back"

// missingOutput says to a command's reader how much of its output it was not
// given.
func missingOutput(bytes uint64) string {
	return fmt.Sprintf("mica: %d bytes of the command's output are missing", bytes)
}

// execInput is an exec's stdin path, open, and where its relay takes it up.
type execInput struct {
	path *os.File
	// offset is how much of the input micad was given, and rest what an earlier
	// node agent read after it that the command had not taken.
	offset uint64
	rest   []byte
	// resumed says an earlier node agent relayed the input, so its writer came
	// already.
	resumed bool
}

// writerLeft reports whether the path has neither input nor a writer. It does
// not wait, and leaves input it had to read for that in rest.
func (in *execInput) writerLeft() bool {
	conn, err := in.path.SyscallConn()
	if err != nil {
		return false
	}
	var first [1]byte
	n := -1
	if err := conn.Read(func(fd uintptr) bool {
		n, err = syscall.Read(int(fd), first[:])
		return true
	}); err != nil {
		return false
	}
	in.rest = append(in.rest, first[:max(n, 0)]...)
	return n == 0 && err == nil
}

// relayInput copies an exec's stdin path to micad from where an earlier relay
// stopped, and closes the input at the path's end. Input the command has not
// taken yet, since it reads none or waits for the reader of its output, is
// written again until it takes it, and at the node agent's stop is left in the
// records for the next. Once the command refuses input the rest is read and
// dropped, so its writer does not wait on the shim's end of the path.
func (s *Shim) relayInput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, containerID, execID, machineID, name, runtimeExecID string, from execInput) {
	in := from.path
	defer in.Close()
	stop := context.AfterFunc(ctx, func() { _ = in.Close() })
	defer stop()
	if !from.resumed {
		if err := awaitWriter(in); err != nil {
			if ctx.Err() == nil {
				s.log.Warn("await exec input", "exec", runtimeExecID, "error", err)
			}
			s.recordInput(containerID, execID, func(e *process) { e.InputAwaited = true })
			return
		}
	}
	offset, refused := from.offset, false
	buf := make([]byte, 32<<10)
	for {
		n, closing := copy(buf, from.rest), false
		from.rest = from.rest[n:]
		if n == 0 {
			var err error
			n, err = in.Read(buf)
			closing = errors.Is(err, io.EOF)
			if err != nil && !closing {
				return
			}
		}
		if !closing && (refused || n == 0) {
			continue
		}
		end := offset + uint64(n)
		for !refused {
			left := buf[n-int(end-offset) : n]
			var err error
			offset, err = writeInput(ctx, runtime, machineID, name, runtimeExecID, offset, left, closing)
			if err == nil {
				break
			}
			left = buf[n-int(end-offset) : n]
			var again bool
			if machineID, again = s.inputAgain(ctx, runtime, containerID, machineID, err); !again && ctx.Err() == nil {
				s.log.Warn("write exec input", "exec", runtimeExecID, "untaken", len(left), "error", err)
				refused = true
				continue
			}
			select {
			case <-ctx.Done():
				s.recordInput(containerID, execID, func(e *process) {
					e.InputWritten, e.InputRest, e.InputEnded = offset, slices.Concat(left, from.rest), closing
				})
				return
			case <-time.After(s.watchInterval):
			}
		}
		s.recordInput(containerID, execID, func(e *process) {
			e.InputWritten, e.InputRest, e.InputClosed = offset, slices.Clone(from.rest), closing
		})
		if closing {
			return
		}
	}
}

// recordInput changes the record of a running exec's input.
func (s *Shim) recordInput(containerID, execID string, change func(*process)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.recs.Containers[containerID]
	if !ok {
		return
	}
	e, ok := c.Execs[execID]
	if !ok || e.Status != statusRunning {
		return
	}
	change(e)
	if err := s.save(); err != nil {
		s.log.Warn("save records", "error", err)
	}
}

// inputAgain reports whether input that failed with err on the Machine
// machineID is to be written again, and to which Machine. It is not once micad
// refuses it on a VM that runs: the command has ended or takes no more.
func (s *Shim) inputAgain(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, containerID, machineID string, err error) (string, bool) {
	s.mu.Lock()
	c := s.recs.Containers[containerID]
	if c != nil {
		c = s.recs.Containers[c.SandboxID]
	}
	if c == nil {
		s.mu.Unlock()
		return machineID, false
	}
	now, away := c.MachineID, c.Disk != nil || s.restarts[c.MachineID]%2 != 0
	s.mu.Unlock()
	switch {
	case away || now != machineID:
		return now, true
	}
	switch v1alpha2.KindOf(err) {
	case v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED:
		return now, false
	case v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED:
		m, err := runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: now})
		return now, err != nil || m.GetMachine().GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING
	}
	return now, true
}

// hasReader reports whether a process holds the read end of the FIFO at path.
func hasReader(path string) bool {
	w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	_ = w.Close()
	return true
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
