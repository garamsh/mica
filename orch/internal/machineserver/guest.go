package machineserver

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// raw is a body answered as it is, as a guest file's content is.
type raw []byte

func (h *handler) exec(r *http.Request, caller string) (int, any, error) {
	var e machineapi.ExecRequest
	if err := decode(r, &e); err != nil {
		return 0, nil, err
	}
	out, err := h.Machines.Exec(r.Context(), caller, r.PathValue("name"), e)
	return http.StatusOK, out, err
}

func (h *handler) readFile(r *http.Request, caller string) (int, any, error) {
	b, err := h.Machines.ReadFile(r.Context(), caller, r.PathValue("name"), r.URL.Query().Get("path"))
	return http.StatusOK, raw(b), err
}

func (h *handler) writeFile(r *http.Request, caller string) (int, any, error) {
	b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, machineapi.MaxGuestBytes))
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return 0, nil, errTooLarge
	}
	if err != nil {
		return 0, nil, errBody
	}
	return http.StatusNoContent, nil, h.Machines.WriteFile(r.Context(), caller, r.PathValue("name"), r.URL.Query().Get("path"), b)
}

func (h *handler) startExec(r *http.Request, caller string) (int, any, error) {
	var e machineapi.ExecSessionRequest
	if err := decode(r, &e); err != nil {
		return 0, nil, err
	}
	s, err := h.Machines.StartExecSession(r.Context(), caller, r.PathValue("name"), r.PathValue("id"), e)
	return http.StatusOK, s, err
}

func (h *handler) execInput(r *http.Request, caller string) (int, any, error) {
	var in machineapi.ExecInputRequest
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	out, err := h.Machines.WriteExecInput(r.Context(), caller, r.PathValue("name"), r.PathValue("id"), in)
	return http.StatusOK, out, err
}

func (h *handler) execSignal(r *http.Request, caller string) (int, any, error) {
	var in machineapi.ExecSignalRequest
	if err := decode(r, &in); err != nil {
		return 0, nil, err
	}
	return http.StatusNoContent, nil, h.Machines.SignalExec(r.Context(), caller, r.PathValue("name"), r.PathValue("id"), in.Signal)
}

// streamWrite is how long one write of the output stream may take before its reader is given up:
// the server's WriteTimeout would cut a stream that runs longer than it, so each write sets its own.
const streamWrite = 30 * time.Second

// execOutput relays the host's NDJSON as it comes, flushing each write. An error before the first
// byte is the usual JSON error; after it the stream ends without a status line, which the reader
// takes as a cut and re-attaches from its last offset.
func (h *handler) execOutput(w http.ResponseWriter, r *http.Request) {
	h.serve(func(r *http.Request, caller string) (int, any, error) {
		after := uint64(0)
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return 0, nil, errBody
			}
			after = n
		}
		body, err := h.Machines.ExecOutput(r.Context(), caller, r.PathValue("name"), r.PathValue("id"), after)
		if err != nil {
			return 0, nil, err
		}
		defer body.Close()
		rc := http.NewResponseController(w)
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		_ = rc.Flush() // a silent command's reader gets its headers now, not with its first byte
		buf := make([]byte, 32<<10)
		for {
			n, rerr := body.Read(buf)
			if n > 0 {
				_ = rc.SetWriteDeadline(time.Now().Add(streamWrite))
				if _, err := w.Write(buf[:n]); err != nil {
					return 0, nil, nil
				}
				_ = rc.Flush()
			}
			if rerr != nil {
				return 0, nil, nil
			}
		}
	})(w, r)
}
