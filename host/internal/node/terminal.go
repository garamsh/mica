package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// sigHUP ends a terminal's command when its client goes, as a closed
// terminal does.
const sigHUP = 1

// terminalLineBytes bounds one request line of a terminal.
const terminalLineBytes = 1 << 20

// signalGrace bounds the SIGHUP sent after a client goes, since the call's
// own context has ended by then.
const signalGrace = 5 * time.Second

// terminal runs a command on a new pseudo-terminal in the VM, waking it
// first, and relays both ways at once: request lines after the first are
// written to the terminal or resize it, and its output is answered as one
// TerminalEvent per line until the line that carries its exit (ADR 0125
// item 6: authorized once, at the start).
func (a *NodeAPI) terminal(w http.ResponseWriter, r *http.Request, t *callTarget) {
	if r.ProtoMajor < 2 {
		// Only HTTP/2 lets the input be read while the answer is written and
		// the reading be ended from the handler once the command has ended.
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "a terminal is served over HTTP/2 only", t.id), false)
		return
	}
	lines := bufio.NewScanner(r.Body)
	lines.Buffer(make([]byte, 0, 64<<10), terminalLineBytes)
	var start nodeapi.TerminalStart
	if !lines.Scan() {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "the body has no terminal start line", t.id), false)
		return
	}
	dec := json.NewDecoder(bytes.NewReader(lines.Bytes()))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&start); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, "the first line is not a terminal start: "+err.Error(), t.id), false)
		return
	}
	if err := start.Validate(); err != nil {
		nodeapi.WriteProblem(w, nodeapi.NewProblem(nodeapi.ProblemInvalidRequest, err.Error(), t.id), false)
		return
	}
	if !ensureRunning(r.Context(), w, t.vm, t.id) {
		return
	}
	hold, err := holdsOutput(r.Context(), t.runtime)
	if err != nil {
		runtimeProblem(w, t.id, "read runtime info", err)
		return
	}
	execID := "nodeapi-terminal-" + t.id
	_, err = t.runtime.Exec(r.Context(), &v1alpha2.ExecRequest{
		ExecId:     execID,
		RequestId:  execID,
		MachineId:  t.machineID,
		Container:  t.container,
		Command:    start.Command,
		Env:        start.Env,
		WorkingDir: start.WorkingDir,
		User:       start.User,
		Terminal:   &v1alpha2.TerminalSize{Rows: start.Size.Rows, Columns: start.Size.Columns},
		HoldOutput: hold,
	})
	if err != nil {
		runtimeProblem(w, t.id, "terminal", err)
		return
	}
	w.Header().Set("Content-Type", nodeapi.TerminalContentType)
	w.WriteHeader(http.StatusOK)
	// The client waits for the answer's start before it sends its input.
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var wg sync.WaitGroup
	wg.Go(func() {
		if err := relayTerminalInput(ctx, t.vm, t.container, execID, lines); err != nil && ctx.Err() == nil {
			a.log.Info("node API terminal input", "request_id", t.id, "error", err)
		}
	})
	enc := json.NewEncoder(w)
	send := func(e nodeapi.TerminalEvent) error {
		if err := enc.Encode(e); err != nil {
			return err
		}
		if flusher != nil {
			flusher.Flush()
		}
		return nil
	}
	var taken uint64
	record, err := v1alpha2.ReadContainerOutput(ctx, t.runtime, t.machineID, t.container, execID, 0, func(chunk *v1alpha2.OutputChunk) error {
		taken = chunk.GetOffset() + uint64(len(chunk.GetData()))
		return send(nodeapi.TerminalEvent{Data: chunk.GetData()})
	})
	if err == nil {
		_ = send(nodeapi.TerminalEvent{Exit: execExit(record)})
	} else if earliest, gone := v1alpha2.EarliestOffset(err); gone {
		missing := missingOutput(earliest - min(taken, earliest))
		_ = send(nodeapi.TerminalEvent{Data: []byte(missing + "\r\n")})
		_ = send(nodeapi.TerminalEvent{Exit: &nodeapi.ExecExit{Code: exitCutShort, Reason: missing}})
		taken = earliest
	}
	// Closing the body ends a read the input relay is blocked in.
	cancel()
	_ = r.Body.Close()
	wg.Wait()
	if err != nil {
		// The client went, or the output broke off: the command is ended as
		// a closed terminal ends it.
		hup, done := context.WithTimeout(context.Background(), signalGrace)
		defer done()
		if _, serr := t.runtime.SignalExec(hup, &v1alpha2.SignalExecRequest{MachineId: t.machineID, Container: t.container, ExecId: execID, Signal: sigHUP}); serr != nil && v1alpha2.KindOf(serr) != v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND {
			a.log.Warn("node API terminal hangup", "request_id", t.id, "error", serr)
		}
		a.log.Info("node API terminal ended before its command", "request_id", t.id, "error", err)
		if hold {
			// A command that outlives its hangup writes on with nobody to read
			// it, as after a closed terminal, so its output is taken and
			// dropped until it ends.
			go func() {
				_, _ = v1alpha2.ReadContainerOutput(context.WithoutCancel(ctx), t.runtime, t.machineID, t.container, execID, taken, func(*v1alpha2.OutputChunk) error { return nil })
			}()
		}
	}
}

// relayTerminalInput writes each input line's data to the terminal, from
// where micad last took it, and applies each resize, until the client closes
// the input or the body ends.
func relayTerminalInput(ctx context.Context, target *vm, container, execID string, lines *bufio.Scanner) error {
	var offset uint64
	for lines.Scan() {
		var in nodeapi.TerminalInput
		dec := json.NewDecoder(bytes.NewReader(lines.Bytes()))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fmt.Errorf("an input line is not terminal input: %w", err)
		}
		if in.Resize != nil {
			if err := in.Resize.Validate(); err != nil {
				return err
			}
			if _, err := target.runtime.ResizeTerminal(ctx, &v1alpha2.ResizeTerminalRequest{
				MachineId: target.machineID, Container: container, ExecId: execID,
				Size: &v1alpha2.TerminalSize{Rows: in.Resize.Rows, Columns: in.Resize.Columns},
			}); err != nil {
				return fmt.Errorf("resize: %w", err)
			}
		}
		if len(in.Data) > 0 || in.Close {
			next, err := writeInput(ctx, target.runtime, target.machineID, container, execID, offset, in.Data, in.Close)
			if err != nil {
				return err
			}
			offset = next
		}
		if in.Close {
			return nil
		}
	}
	if err := lines.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// inputBackoff is the first and inputBackoffMax the longest wait before a
// write of input micad took none of is made again.
const (
	inputBackoff    = 5 * time.Millisecond
	inputBackoffMax = 500 * time.Millisecond
)

// writeInput writes data at offset of a command's input, again from micad's
// accepted offset while the command has not taken all of it, and answers the
// offset after it, or after what was taken when it fails. A write micad took
// none of, as when the command reads no input, is made again after a wait that
// doubles up to inputBackoffMax, and is back to inputBackoff once a write takes
// some.
func writeInput(ctx context.Context, runtime v1alpha2.RuntimeServiceClient, machineID, container, execID string, offset uint64, data []byte, closing bool) (uint64, error) {
	end := offset + uint64(len(data))
	wait := inputBackoff
	for {
		resp, err := runtime.WriteExecInput(ctx, &v1alpha2.WriteExecInputRequest{
			MachineId: machineID, Container: container, ExecId: execID, Offset: offset, Data: data, Close: closing,
		})
		if err != nil {
			return offset, fmt.Errorf("write input: %w", err)
		}
		accepted := resp.GetAcceptedOffset()
		if accepted >= end {
			return end, nil
		}
		if accepted < offset {
			return offset, fmt.Errorf("write input: micad took input to %d, before %d", accepted, offset)
		}
		if accepted == offset {
			select {
			case <-ctx.Done():
				return offset, ctx.Err()
			case <-time.After(wait):
			}
			wait = min(2*wait, inputBackoffMax)
			continue
		}
		wait = inputBackoff
		data, offset = data[accepted-offset:], accepted
	}
}
