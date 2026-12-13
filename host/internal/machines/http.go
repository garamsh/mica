package machines

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// maxBody bounds a request body: a spec's files hold at most 1 MiB, base64 in JSON.
const maxBody = 4 << 20

// The listener's timeouts, as orch's: a write allows the longest exec.
const (
	readTimeout  = 2 * time.Minute
	writeTimeout = machineapi.MaxExecSeconds*time.Second + 2*time.Minute
)

// register is the one operation that takes no client certificate: the token is the authentication.
var register = "POST " + machineapi.PathPrefix + "register"

// stream is a body relayed as it is read, flushed at each read: an exec session's output.
type stream struct{ io.ReadCloser }

// streamWrite is how long one write of a stream may take before its reader is given up; the
// listener's writeTimeout would cut a stream that outlives it.
const streamWrite = 30 * time.Second

// relay copies body to w as it comes, each write under its own deadline. It ends without a last
// line when the body or the reader fails, which the reader takes as a cut.
func relay(w http.ResponseWriter, body io.ReadCloser) {
	defer body.Close()
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush() // a silent command's reader gets its headers now, not with its first byte
	buf := make([]byte, 32<<10)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			_ = rc.SetWriteDeadline(time.Now().Add(streamWrite))
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			_ = rc.Flush()
		}
		if err != nil {
			return
		}
	}
}

// raw is a body answered as it is, not as JSON.
type raw []byte

// Handler serves the Machine API to callers whose certificate the TLS configuration verified.
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	p := machineapi.PathPrefix
	m.HandleFunc("GET "+p+"info", s.handle(func(string, *http.Request) (int, any, error) {
		return http.StatusOK, machineapi.Info{Version: machineapi.Version, SpecRelease: machineapi.SpecRelease, Capabilities: offered()}, nil
	}))
	m.HandleFunc("PUT "+p+"machines/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		var spec machineapi.Spec
		if err := decode(r, &spec); err != nil {
			return 0, nil, err
		}
		mc, created, err := s.create(c, r.PathValue("name"), spec)
		return createdOr(created), mc, err
	}))
	m.HandleFunc("GET "+p+"machines", s.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, s.machines(c), nil
	}))
	m.HandleFunc("GET "+p+"machines/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := s.machine(c, r.PathValue("name"))
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/start", s.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := s.setState(c, r.PathValue("name"), machineapi.StateRunning, 0)
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/stop", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.StopRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		if err := req.Check(); err != nil {
			return 0, nil, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
		}
		mc, err := s.setState(c, r.PathValue("name"), machineapi.StateStopped, req.GraceSeconds)
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("DELETE "+p+"machines/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := s.deleteMachine(c, r.PathValue("name"))
		return http.StatusAccepted, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/exec", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.ExecRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		out, err := s.exec(r.Context(), c, r.PathValue("name"), req)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("PUT "+p+"machines/{name}/execs/{id}", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.ExecSessionRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		out, err := s.startExec(r.Context(), c, r.PathValue("name"), r.PathValue("id"), req)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/execs/{id}/input", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.ExecInputRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		out, err := s.execInput(r.Context(), c, r.PathValue("name"), r.PathValue("id"), req)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/execs/{id}/signal", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.ExecSignalRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, s.execSignal(r.Context(), c, r.PathValue("name"), r.PathValue("id"), req)
	}))
	m.HandleFunc("GET "+p+"machines/{name}/execs/{id}/output", s.handle(func(c string, r *http.Request) (int, any, error) {
		after := uint64(0)
		if v := r.URL.Query().Get("after"); v != "" {
			n, err := strconv.ParseUint(v, 10, 64)
			if err != nil {
				return 0, nil, refuse(http.StatusBadRequest, machineapi.CodeInvalid, "after: %q is not an offset", v)
			}
			after = n
		}
		body, err := s.execOutput(r.Context(), c, r.PathValue("name"), r.PathValue("id"), after)
		return http.StatusOK, stream{body}, err
	}))
	m.HandleFunc("GET "+p+"machines/{name}/files", s.handle(func(c string, r *http.Request) (int, any, error) {
		b, err := s.readFile(r.Context(), c, r.PathValue("name"), r.URL.Query().Get("path"))
		return http.StatusOK, raw(b), err
	}))
	m.HandleFunc("PUT "+p+"machines/{name}/files", s.handle(func(c string, r *http.Request) (int, any, error) {
		b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, machineapi.MaxGuestBytes))
		if err != nil {
			return 0, nil, refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "the file is larger than %d bytes", machineapi.MaxGuestBytes)
		}
		return http.StatusNoContent, nil, s.writeFile(r.Context(), c, r.PathValue("name"), r.URL.Query().Get("path"), b)
	}))
	m.HandleFunc("GET "+p+"events", s.handle(func(c string, r *http.Request) (int, any, error) {
		page, err := s.events(c, r.URL.Query().Get("since"))
		return http.StatusOK, page, err
	}))
	m.HandleFunc("PUT "+p+"snapshots/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.SnapshotRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		snap, created, err := s.putSnapshot(c, r.PathValue("name"), req)
		return createdOr(created), snap, err
	}))
	m.HandleFunc("GET "+p+"snapshots", s.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, s.snapshots(c), nil
	}))
	m.HandleFunc("GET "+p+"snapshots/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		snap, err := s.snapshot(c, r.PathValue("name"))
		return http.StatusOK, snap, err
	}))
	m.HandleFunc("DELETE "+p+"snapshots/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, s.deleteSnapshot(c, r.PathValue("name"))
	}))
	m.HandleFunc("PUT "+p+"aliases/{hostname}", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.AliasRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, err
		}
		a, created, err := s.putAlias(c, r.PathValue("hostname"), req)
		return createdOr(created), a, err
	}))
	m.HandleFunc("GET "+p+"aliases/{hostname}", s.handle(func(c string, r *http.Request) (int, any, error) {
		a, err := s.alias(c, r.PathValue("hostname"))
		return http.StatusOK, a, err
	}))
	m.HandleFunc("DELETE "+p+"aliases/{hostname}", s.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, s.deleteAlias(c, r.PathValue("hostname"))
	}))
	m.HandleFunc("PUT "+p+"secrets/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		var req machineapi.SecretRequest
		if err := decode(r, &req); err != nil {
			return 0, nil, unquoted(err)
		}
		keys, err := s.gatewayKeys(r.Context())
		if err != nil {
			return 0, nil, err
		}
		sc, created, err := s.putSecret(c, r.PathValue("name"), req, keys)
		return createdOr(created), sc, err
	}))
	m.HandleFunc("GET "+p+"gateway-keys", s.handle(func(_ string, r *http.Request) (int, any, error) {
		keys, err := s.gatewayKeys(r.Context())
		return http.StatusOK, machineapi.GatewayKeyList{Keys: keys}, err
	}))
	m.HandleFunc("GET "+p+"secrets", s.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, s.secrets(c), nil
	}))
	m.HandleFunc("GET "+p+"secrets/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		sc, err := s.secret(c, r.PathValue("name"))
		return http.StatusOK, sc, err
	}))
	m.HandleFunc("DELETE "+p+"secrets/{name}", s.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, s.deleteSecret(c, r.PathValue("name"))
	}))
	m.HandleFunc(register, s.answer(s.register))
	m.HandleFunc("POST "+p+"renew", s.handle(func(_ string, r *http.Request) (int, any, error) {
		cred, err := s.renew(r)
		return http.StatusOK, cred, err
	}))
	m.HandleFunc("/", s.handle(func(_ string, r *http.Request) (int, any, error) {
		return 0, nil, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no operation %s %s", r.Method, r.URL.Path)
	}))
	return m
}

func createdOr(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// handle answers op's result to the caller the request's certificate names.
func (s *Server) handle(op func(caller string, r *http.Request) (int, any, error)) http.HandlerFunc {
	return s.answer(func(r *http.Request) (int, any, error) {
		caller, err := s.callerOf(r)
		if err != nil {
			return 0, nil, err
		}
		return op(caller, r)
	})
}

// answer writes op's result, or its refusal.
func (s *Server) answer(op func(r *http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if v := recover(); v != nil {
				s.o.Log.Error("a Machine API handler panicked", "method", r.Method, "path", r.URL.Path, "panic", v)
				writeJSON(w, http.StatusInternalServerError, machineapi.ErrorBody{Error: "internal error", Code: machineapi.CodeInternal})
			}
		}()
		status, body, err := op(r)
		if err != nil {
			var rf *refusal
			if !errors.As(err, &rf) {
				s.o.Log.Error("a Machine API request failed", "method", r.Method, "path", r.URL.Path, "err", err.Error())
				rf = &refusal{status: http.StatusInternalServerError, code: machineapi.CodeInternal, msg: "internal error"}
			}
			writeJSON(w, rf.status, machineapi.ErrorBody{Error: rf.msg, Code: rf.code, Earliest: rf.earliest})
			return
		}
		switch b := body.(type) {
		case nil:
			w.WriteHeader(status)
		case stream:
			relay(w, b.ReadCloser)
		case raw:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(status)
			_, _ = w.Write(b)
		default:
			writeJSON(w, status, b)
		}
	}
}

// callerOf returns the caller the verified client certificate names, checked against the
// revocation list; a certificate of another role, or none, is 403.
func (s *Server) callerOf(r *http.Request) (string, error) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		return "", refuse(http.StatusForbidden, machineapi.CodeForbidden, "a caller certificate is required")
	}
	var crl *identity.CRL
	if s.o.Revocations != nil {
		var err error
		if crl, err = s.o.Revocations.Current(r.Context()); err != nil {
			s.o.Log.Error("no revocation list", "err", err.Error())
			return "", refuse(http.StatusServiceUnavailable, machineapi.CodeUnavailable, "the revocation list is not available")
		}
	}
	who, err := identity.Authenticate(r.TLS.VerifiedChains, crl)
	if err != nil {
		return "", refuse(http.StatusForbidden, machineapi.CodeForbidden, "%v", err)
	}
	name, ok := identity.CallerName(who)
	if !ok {
		return "", refuse(http.StatusForbidden, machineapi.CodeForbidden, "the Machine API serves the role caller only")
	}
	return name, nil
}

// decode reads the request's body, one JSON value of out's fields or nothing, into out.
func decode(r *http.Request, out any) error {
	d := json.NewDecoder(http.MaxBytesReader(nil, r.Body, maxBody))
	d.DisallowUnknownFields()
	err := d.Decode(out)
	if err == nil {
		if _, err = d.Token(); err == nil {
			err = errors.New("data after the value")
		}
	}
	var big *http.MaxBytesError
	switch {
	case errors.As(err, &big):
		return refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "the body is above %d bytes", maxBody)
	case errors.Is(err, io.EOF):
		return nil
	}
	return refuse(http.StatusBadRequest, machineapi.CodeInvalid, "the body is not the operation's JSON: %v", err)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// TLSConfig is the Machine API listener's configuration from the host API's: the same serving pair
// and client authorities, TLS 1.3, with a client certificate taken where one is given, since
// register takes none, and checked against the revocation list per request, so a revoked caller is
// answered 403.
func TLSConfig(host *tls.Config) *tls.Config {
	conf := func(c *tls.Config) *tls.Config {
		c = c.Clone()
		c.MinVersion, c.ClientAuth, c.VerifyConnection, c.GetConfigForClient = tls.VersionTLS13, tls.VerifyClientCertIfGiven, nil, nil
		return c
	}
	out := conf(host)
	out.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		if host.GetConfigForClient == nil {
			return conf(host), nil
		}
		c, err := host.GetConfigForClient(hello)
		if err != nil || c == nil {
			return c, err
		}
		return conf(c), nil
	}
	return out
}

// Serve serves the Machine API on ln over conf until ctx ends.
func (s *Server) Serve(ctx context.Context, ln net.Listener, conf *tls.Config) error {
	srv := &http.Server{Handler: s.Handler(), TLSConfig: conf, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: readTimeout, WriteTimeout: writeTimeout}
	go func() {
		<-ctx.Done()
		sh, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sh)
	}()
	if err := srv.Serve(tls.NewListener(ln, conf)); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
