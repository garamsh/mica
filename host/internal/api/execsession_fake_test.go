package api

import (
	"context"
	"fmt"
	"reflect"
	"time"

	"github.com/garamsh/mvmd/host/internal/mvmd"
)

// StartExec starts a session of the fake's own: "echo-stdin" writes nothing at its start, then each input it is given to its
// output and exits 0 when the input is closed, "absent" does not start, and any other writes
// "started" and runs until a signal ends it. A fake with sessionLimit set refuses a start past it.
func (f *fakeRuntime) StartExec(_ context.Context, machineID, execID string, start mvmd.ExecStart) (mvmd.ExecRecord, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.machines[machineID]; !ok || m.State != mvmd.StateRunning {
		return mvmd.ExecRecord{}, fmt.Errorf("%w: %s is not running", mvmd.ErrPrecondition, machineID)
	}
	if err := f.step("startExec " + machineID); err != nil {
		return mvmd.ExecRecord{}, err
	}
	if x, ok := f.execs[execID]; ok {
		if !reflect.DeepEqual(x.start, start) {
			return mvmd.ExecRecord{}, fmt.Errorf("%w: %s runs another command", mvmd.ErrConflict, execID)
		}
		return x.record, nil
	}
	if f.sessionLimit > 0 {
		running := 0
		for _, x := range f.execs {
			select {
			case <-x.done:
			default:
				running++
			}
		}
		if running >= f.sessionLimit {
			return mvmd.ExecRecord{}, fmt.Errorf("%w: %d sessions run", mvmd.ErrExhausted, running)
		}
	}
	x := &fakeExec{command: start.Command, start: start, stdin: start.Stdin, done: make(chan struct{}), changed: make(chan struct{})}
	f.execs[execID] = x
	if start.Command[0] == "absent" {
		x.record = mvmd.ExecRecord{Status: mvmd.ExecNotStarted, Reason: "absent: no such file"}
		close(x.done)
		return x.record, nil
	}
	if start.Command[0] != "echo-stdin" {
		x.append(false, []byte("started\n"))
	}
	if start.TimeoutSeconds > 0 {
		time.AfterFunc(time.Duration(start.TimeoutSeconds)*time.Second, func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			select {
			case <-x.done:
			default:
				x.record = mvmd.ExecRecord{Status: mvmd.ExecExited, TermSignal: 9, TimedOut: true}
				close(x.done)
				x.append(false, nil)
			}
		})
	}
	return x.record, nil
}

// append adds output and wakes the readers waiting for it. The caller holds the fake's lock.
func (x *fakeExec) append(stderr bool, b []byte) {
	var at uint64
	if n := len(x.output); n > 0 {
		at = x.output[n-1].Offset + uint64(len(x.output[n-1].Data))
	}
	x.output = append(x.output, mvmd.Chunk{Stderr: stderr, Offset: at, Data: b})
	close(x.changed)
	x.changed = make(chan struct{})
}

func (f *fakeRuntime) WriteExecInput(_ context.Context, _, execID string, offset uint64, data []byte, closeInput bool) (mvmd.ExecInput, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.execs[execID]
	if !ok {
		return mvmd.ExecInput{}, mvmd.ErrNotFound
	}
	select {
	case <-x.done:
		if !x.closed {
			return mvmd.ExecInput{}, fmt.Errorf("%w: the command has ended", mvmd.ErrPrecondition)
		}
	default:
	}
	if !x.stdin {
		return mvmd.ExecInput{}, fmt.Errorf("%w: the command has no input", mvmd.ErrPrecondition)
	}
	taken := uint64(len(x.input))
	switch {
	case offset > taken:
		return mvmd.ExecInput{}, fmt.Errorf("%w: offset %d is past the %d taken", mvmd.ErrInvalid, offset, taken)
	case x.closed && (closeInput && offset+uint64(len(data)) == taken) || x.closed && len(data) == 0:
		return mvmd.ExecInput{Accepted: taken, Closed: true}, nil
	case x.closed && offset+uint64(len(data)) > taken:
		return mvmd.ExecInput{}, fmt.Errorf("%w: the input is closed", mvmd.ErrPrecondition)
	}
	if skip := taken - offset; skip < uint64(len(data)) {
		fresh := data[skip:]
		x.input = append(x.input, fresh...)
		x.append(false, fresh)
	}
	if closeInput {
		x.closed = true
		x.record = mvmd.ExecRecord{Status: mvmd.ExecExited}
		close(x.done)
	}
	return mvmd.ExecInput{Accepted: uint64(len(x.input)), Closed: x.closed}, nil
}

// forgetOutput drops all the output the exec holds so far, as the guest's retention drops the
// oldest, and returns the offset it is held from.
func (f *fakeRuntime) forgetOutput(execID string) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	x, ok := f.execs[execID]
	if !ok {
		return 0
	}
	for _, c := range x.output {
		x.earliest = max(x.earliest, c.Offset+uint64(len(c.Data)))
	}
	return x.earliest
}
