package session

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"

	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
)

const (
	// processGroupRelease is the release of the runtime API from which a command runs in a process
	// group of its own, and processGroupFeature what its Guest Agent reports then (RA-204).
	processGroupRelease = 20
	processGroupFeature = "process-group/v1"
	// guestKeptBytes is how much output of a command the Guest Agent keeps by default.
	guestKeptBytes = 16 << 20
	// inputCallTimeout bounds one write of input, which the Guest Agent answers within its own wait.
	inputCallTimeout = 30 * time.Second
)

// runtimeProcesses runs commands in one Machine through the runtime API.
type runtimeProcesses struct {
	runtime v1alpha2.RuntimeServiceClient
	machine string

	mu sync.Mutex
	// unsettled are the commands whose start was never answered: micad may yet record them, so that
	// it has none of one does not say that it will not run.
	unsettled map[ProcessRef]bool
}

// NewRuntimeProcesses returns the Processes of the Machine of this id.
func NewRuntimeProcesses(runtime v1alpha2.RuntimeServiceClient, machine string) Processes {
	return &runtimeProcesses{runtime: runtime, machine: machine, unsettled: map[ProcessRef]bool{}}
}

// Adopt implements Processes.
func (r *runtimeProcesses) Adopt(ref ProcessRef) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.unsettled[ref] = true
}

// InputTaken implements Processes: a write of nothing answers it.
func (r *runtimeProcesses) InputTaken(ctx context.Context, ref ProcessRef) (uint64, bool, error) {
	response, err := r.runtime.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{MachineId: r.machine, Container: ref.Container, ExecId: ref.ID})
	if err != nil {
		return 0, false, fmt.Errorf("ask for the input taken: %w", err)
	}
	return response.GetAcceptedOffset(), response.GetClosed(), nil
}

func (r *runtimeProcesses) KeptBytes() uint64 { return guestKeptBytes }

// Start implements Processes. A start whose answer is lost is repeated until ctx ends, which runs
// the command once (RA-17).
func (r *runtimeProcesses) Start(ctx context.Context, ref ProcessRef, spec *computerv1alpha1.StartProcess) error {
	if err := r.supported(ctx); err != nil {
		return err
	}
	request := &v1alpha2.ExecRequest{
		MachineId: r.machine, Container: ref.Container, ExecId: ref.ID, RequestId: rand.Text(),
		Command: spec.GetCommand(), Env: spec.GetEnv(), WorkingDir: spec.GetWorkingDir(), User: spec.GetUser(),
		Stdin: spec.GetTakesInput(), ProcessGroup: true,
	}
	for first := true; ; first = false {
		response, err := r.runtime.Exec(ctx, request)
		if err == nil {
			if record := response.GetRecord(); record.GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED {
				return fmt.Errorf("%w: %s", ErrNotStarted, record.GetReason())
			}
			return nil
		}
		switch v1alpha2.KindOf(err) {
		case v1alpha2.OutcomeKind_OUTCOME_KIND_EXHAUSTED:
			return ErrTooMany
		case v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT:
			return fmt.Errorf("%w: %w", ErrNotStarted, err)
		case v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND:
			// To a repeat it says nothing of the first request (RA-204).
			if first {
				if state, known := r.state(ctx); known && state == v1alpha2.MachineState_MACHINE_STATE_PAUSED {
					return ErrAsleep
				}
				return fmt.Errorf("%w: %w", ErrNotStarted, err)
			}
		}
		select {
		case <-ctx.Done():
			r.mu.Lock()
			defer r.mu.Unlock()
			r.unsettled[ref] = true
			return fmt.Errorf("start the command: %w", err)
		case <-time.After(retry):
		}
	}
}

// supported answers why the Machine cannot run a command, or nil. No command was asked for.
func (r *runtimeProcesses) supported(ctx context.Context) error {
	info, err := r.runtime.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	inspected, err := r.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: r.machine})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	machine := inspected.GetMachine()
	switch {
	case machine.GetState() == v1alpha2.MachineState_MACHINE_STATE_PAUSED:
		return ErrAsleep
	case machine.GetState() != v1alpha2.MachineState_MACHINE_STATE_RUNNING:
		return fmt.Errorf("%w: the Machine does not run", ErrNotStarted)
	// A node of an earlier release passes on a feature it does not read and drops the field.
	case info.GetRelease() < processGroupRelease,
		!slices.Contains(machine.GetGuestAgent().GetFeatures(), processGroupFeature):
		return ErrUnsupported
	}
	return nil
}

// state answers the Machine's state, a Machine the node has none of being stopped, and whether it
// is known.
func (r *runtimeProcesses) state(ctx context.Context) (v1alpha2.MachineState, bool) {
	inspected, err := r.runtime.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: r.machine})
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
		return v1alpha2.MachineState_MACHINE_STATE_STOPPED, true
	}
	return inspected.GetMachine().GetState(), err == nil
}

// settle answers whether the node's having no record of ref says that its command will not run. For
// one whose start was never answered it takes the exec identifier with a command that cannot start,
// after which the first request is a conflict.
func (r *runtimeProcesses) settle(ctx context.Context, ref ProcessRef) bool {
	r.mu.Lock()
	unsettled := r.unsettled[ref]
	r.mu.Unlock()
	if !unsettled {
		return true
	}
	response, err := r.runtime.Exec(ctx, &v1alpha2.ExecRequest{
		MachineId: r.machine, Container: ref.Container, ExecId: ref.ID, RequestId: rand.Text(),
		Command: []string{"/"}, ProcessGroup: true,
	})
	never := err == nil && response.GetRecord().GetStatus() == v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED
	if err != nil {
		// A stopped Machine runs nothing, and one that runs and finds nothing has no such container.
		state, known := r.state(ctx)
		never = known && (state == v1alpha2.MachineState_MACHINE_STATE_STOPPED ||
			state == v1alpha2.MachineState_MACHINE_STATE_RUNNING && v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND)
	}
	// With a conflict the first request was recorded after all.
	if never || v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.unsettled, ref)
	}
	return never
}

// Signal implements Processes.
func (r *runtimeProcesses) Signal(ctx context.Context, ref ProcessRef, signal int32) error {
	send := func() error {
		_, err := r.runtime.SignalExec(ctx, &v1alpha2.SignalExecRequest{
			MachineId: r.machine, Container: ref.Container, ExecId: ref.ID, Signal: signal,
		})
		return err
	}
	err := send()
	// A command that ended with no process left and a Machine that does not run are both a failed
	// precondition. The signal is sent again where the Machine runs, as it may have resumed between.
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
		switch state, known := r.state(ctx); {
		case !known:
		case state == v1alpha2.MachineState_MACHINE_STATE_STOPPED:
			return ErrNoProcess
		case state == v1alpha2.MachineState_MACHINE_STATE_RUNNING:
			if err = send(); v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED {
				return ErrNoProcess
			}
		}
	}
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND && r.settle(ctx, ref) {
		return ErrNoProcess
	}
	return err
}

// WriteInput implements Processes. A write that was sent is waited for after ctx ended, so that the
// offset it answers is what the command took.
func (r *runtimeProcesses) WriteInput(ctx context.Context, ref ProcessRef, offset uint64, data []byte, end bool) (uint64, error) {
	for {
		if err := ctx.Err(); err != nil {
			return offset, err
		}
		call, cancel := context.WithTimeout(context.WithoutCancel(ctx), inputCallTimeout)
		response, err := r.runtime.WriteExecInput(call, &v1alpha2.WriteExecInputRequest{
			MachineId: r.machine, Container: ref.Container, ExecId: ref.ID, Offset: offset, Data: data, Close: end,
		})
		cancel()
		if err != nil {
			return offset, fmt.Errorf("write the input: %w", err)
		}
		taken := min(response.GetAcceptedOffset()-offset, uint64(len(data)))
		offset, data = offset+taken, data[taken:]
		if len(data) == 0 && (!end || response.GetClosed()) {
			return offset, nil
		}
	}
}

// Output implements Processes.
func (r *runtimeProcesses) Output(ctx context.Context, ref ProcessRef, from uint64, fn func(uint64, computerv1alpha1.Output, []byte) error) (*computerv1alpha1.ProcessEnd, error) {
	record, err := v1alpha2.ReadContainerOutput(ctx, r.runtime, r.machine, ref.Container, ref.ID, from, func(chunk *v1alpha2.OutputChunk) error {
		output := computerv1alpha1.Output_OUTPUT_STDOUT
		if chunk.GetStream() == v1alpha2.OutputStream_OUTPUT_STREAM_STDERR {
			output = computerv1alpha1.Output_OUTPUT_STDERR
		}
		return fn(chunk.GetOffset(), output, chunk.GetData())
	})
	if earliest, gone := v1alpha2.EarliestOffset(err); gone {
		return nil, &NotKeptError{Earliest: earliest}
	}
	if v1alpha2.KindOf(err) == v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND && r.settle(ctx, ref) {
		return nil, ErrNoProcess
	}
	if err != nil {
		return nil, err
	}
	return endOf(record)
}

func endOf(record *v1alpha2.ExecRecord) (*computerv1alpha1.ProcessEnd, error) {
	switch record.GetStatus() {
	case v1alpha2.ExecStatus_EXEC_STATUS_EXITED:
		if signal := record.GetTermSignal(); signal != 0 {
			return &computerv1alpha1.ProcessEnd{Code: 128 + signal, Signal: signal}, nil
		}
		return &computerv1alpha1.ProcessEnd{Code: record.GetExitCode()}, nil
	case v1alpha2.ExecStatus_EXEC_STATUS_NOT_STARTED:
		return &computerv1alpha1.ProcessEnd{Code: 127, Reason: "the command did not start"}, nil
	case v1alpha2.ExecStatus_EXEC_STATUS_CUT_SHORT:
		return &computerv1alpha1.ProcessEnd{Code: 128 + sigKill, Signal: sigKill, Reason: record.GetReason()}, nil
	}
	return nil, errors.New("the output ended without the command's end")
}
