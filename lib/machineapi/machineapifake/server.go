package machineapifake

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// CallerRole is the OrganizationalUnit of a caller certificate (naru ADR 0108 item 4).
const CallerRole = "caller"

// maxBody bounds a request body: a spec's files hold at most 1 MiB, base64 in JSON.
const maxBody = 4 << 20

func (f *Fake) routes() {
	m := http.NewServeMux()
	p := machineapi.PathPrefix
	m.HandleFunc("GET "+p+"info", f.handle(func(string, *http.Request) (int, any, error) {
		return http.StatusOK, machineapi.Info{Version: machineapi.Version, SpecRelease: machineapi.SpecRelease, Capabilities: offered()}, nil
	}))
	m.HandleFunc("GET "+p+"gateway-keys", f.handle(func(string, *http.Request) (int, any, error) {
		keys := slices.SortedFunc(slices.Values(f.o.GatewayKeys), func(a, b machineapi.GatewayKey) int { return strings.Compare(a.ID, b.ID) })
		return http.StatusOK, machineapi.GatewayKeyList{Keys: append([]machineapi.GatewayKey{}, keys...)}, nil
	}))
	m.HandleFunc("PUT "+p+"machines/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		var spec machineapi.Spec
		if err := decode(r, &spec); err != nil {
			return 0, nil, err
		}
		mc, created, err := f.create(c, r.PathValue("name"), spec)
		return createdOr(created), mc, err
	}))
	m.HandleFunc("GET "+p+"machines", f.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, f.machines(c), nil
	}))
	m.HandleFunc("GET "+p+"machines/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := f.machine(c, r.PathValue("name"))
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/start", f.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := f.setState(c, r.PathValue("name"), machineapi.StateRunning)
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/stop", f.handle(func(c string, r *http.Request) (int, any, error) {
		var s machineapi.StopRequest
		if err := decode(r, &s); err != nil {
			return 0, nil, err
		}
		if err := s.Check(); err != nil {
			return 0, nil, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
		}
		mc, err := f.setState(c, r.PathValue("name"), machineapi.StateStopped)
		return http.StatusOK, mc, err
	}))
	m.HandleFunc("DELETE "+p+"machines/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		mc, err := f.deleteMachine(c, r.PathValue("name"))
		return http.StatusAccepted, mc, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/exec", f.handle(func(c string, r *http.Request) (int, any, error) {
		var e machineapi.ExecRequest
		if err := decode(r, &e); err != nil {
			return 0, nil, err
		}
		out, err := f.exec(r.Context(), c, r.PathValue("name"), e)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("PUT "+p+"machines/{name}/execs/{id}", f.handle(func(c string, r *http.Request) (int, any, error) {
		var e machineapi.ExecSessionRequest
		if err := decode(r, &e); err != nil {
			return 0, nil, err
		}
		out, err := f.startExec(c, r.PathValue("name"), r.PathValue("id"), e)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/execs/{id}/input", f.handle(func(c string, r *http.Request) (int, any, error) {
		var e machineapi.ExecInputRequest
		if err := decode(r, &e); err != nil {
			return 0, nil, err
		}
		out, err := f.execInput(c, r.PathValue("name"), r.PathValue("id"), e)
		return http.StatusOK, out, err
	}))
	m.HandleFunc("POST "+p+"machines/{name}/execs/{id}/signal", f.handle(func(c string, r *http.Request) (int, any, error) {
		var e machineapi.ExecSignalRequest
		if err := decode(r, &e); err != nil {
			return 0, nil, err
		}
		return http.StatusNoContent, nil, f.execSignal(c, r.PathValue("name"), r.PathValue("id"), e)
	}))
	m.HandleFunc("GET "+p+"machines/{name}/execs/{id}/output", f.handle(func(c string, r *http.Request) (int, any, error) {
		out, err := f.execOutput(r.Context(), c, r.PathValue("name"), r.PathValue("id"), r.URL.Query().Get("after"))
		return http.StatusOK, out, err
	}))
	m.HandleFunc("GET "+p+"machines/{name}/files", f.handle(func(c string, r *http.Request) (int, any, error) {
		b, err := f.readFile(c, r.PathValue("name"), r.URL.Query().Get("path"))
		return http.StatusOK, raw(b), err
	}))
	m.HandleFunc("PUT "+p+"machines/{name}/files", f.handle(func(c string, r *http.Request) (int, any, error) {
		b, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, machineapi.MaxGuestBytes))
		if err != nil {
			return 0, nil, refuse(http.StatusRequestEntityTooLarge, machineapi.CodeInvalid, "the file is larger than %d bytes", machineapi.MaxGuestBytes)
		}
		return http.StatusNoContent, nil, f.writeFile(c, r.PathValue("name"), r.URL.Query().Get("path"), b)
	}))
	m.HandleFunc("GET "+p+"events", f.handle(func(c string, r *http.Request) (int, any, error) {
		page, err := f.events(c, r.URL.Query().Get("since"))
		return http.StatusOK, page, err
	}))
	m.HandleFunc("PUT "+p+"snapshots/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		var s machineapi.SnapshotRequest
		if err := decode(r, &s); err != nil {
			return 0, nil, err
		}
		snap, created, err := f.putSnapshot(c, r.PathValue("name"), s)
		return createdOr(created), snap, err
	}))
	m.HandleFunc("GET "+p+"snapshots", f.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, f.snapshots(c), nil
	}))
	m.HandleFunc("GET "+p+"snapshots/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		s, err := f.snapshot(c, r.PathValue("name"))
		return http.StatusOK, s, err
	}))
	m.HandleFunc("DELETE "+p+"snapshots/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, f.deleteSnapshot(c, r.PathValue("name"))
	}))
	m.HandleFunc("PUT "+p+"aliases/{hostname}", f.handle(func(c string, r *http.Request) (int, any, error) {
		var a machineapi.AliasRequest
		if err := decode(r, &a); err != nil {
			return 0, nil, err
		}
		al, created, err := f.putAlias(c, r.PathValue("hostname"), a)
		return createdOr(created), al, err
	}))
	m.HandleFunc("GET "+p+"aliases/{hostname}", f.handle(func(c string, r *http.Request) (int, any, error) {
		al, err := f.alias(c, r.PathValue("hostname"))
		return http.StatusOK, al, err
	}))
	m.HandleFunc("DELETE "+p+"aliases/{hostname}", f.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, f.deleteAlias(c, r.PathValue("hostname"))
	}))
	m.HandleFunc("PUT "+p+"secrets/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		var s machineapi.SecretRequest
		if err := decode(r, &s); err != nil {
			return 0, nil, unquoted(err)
		}
		sc, created, err := f.putSecret(c, r.PathValue("name"), s)
		return createdOr(created), sc, err
	}))
	m.HandleFunc("GET "+p+"secrets", f.handle(func(c string, _ *http.Request) (int, any, error) {
		return http.StatusOK, f.secrets(c), nil
	}))
	m.HandleFunc("GET "+p+"secrets/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		sc, err := f.secret(c, r.PathValue("name"))
		return http.StatusOK, sc, err
	}))
	m.HandleFunc("DELETE "+p+"secrets/{name}", f.handle(func(c string, r *http.Request) (int, any, error) {
		return http.StatusNoContent, nil, f.deleteSecret(c, r.PathValue("name"))
	}))
	m.HandleFunc("POST "+p+"register", f.answer(func(r *http.Request) (int, any, error) {
		c, err := f.register(r)
		return http.StatusOK, c, err
	}))
	m.HandleFunc("POST "+p+"renew", f.handle(func(_ string, r *http.Request) (int, any, error) {
		c, err := f.renew(r)
		return http.StatusOK, c, err
	}))
	m.HandleFunc("/", f.handle(func(_ string, r *http.Request) (int, any, error) {
		return 0, nil, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no operation %s %s", r.Method, r.URL.Path)
	}))
	f.mux = m
}

// ServeHTTP answers the Machine API to a caller certificate and 403 to any other, and register to a
// request with no certificate.
func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) { f.mux.ServeHTTP(w, r) }

// raw is a body answered as it is, not as JSON.
type raw []byte

func createdOr(created bool) int {
	if created {
		return http.StatusCreated
	}
	return http.StatusOK
}

// handle answers op's result to the caller the request's certificate names.
func (f *Fake) handle(op func(caller string, r *http.Request) (int, any, error)) http.HandlerFunc {
	return f.answer(func(r *http.Request) (int, any, error) {
		caller, err := callerOf(r)
		if err != nil {
			return 0, nil, err
		}
		return op(caller, r)
	})
}

// answer writes op's result, or its refusal.
func (f *Fake) answer(op func(r *http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status, body, err := op(r)
		if err != nil {
			status, eb := errorOf(err)
			writeJSON(w, status, eb)
			return
		}
		switch b := body.(type) {
		case nil:
			w.WriteHeader(status)
		case writer:
			b(w)
		case raw:
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(status)
			_, _ = w.Write(b)
		default:
			writeJSON(w, status, b)
		}
	}
}

// callerOf returns the caller the verified client certificate names. The TLS configuration
// verifies the chain; a certificate of another role is refused.
func callerOf(r *http.Request) (string, error) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return "", refuse(http.StatusForbidden, machineapi.CodeForbidden, "a caller certificate is required")
	}
	leaf := r.TLS.PeerCertificates[0]
	if !slices.Equal(leaf.Subject.OrganizationalUnit, []string{CallerRole}) || machineapi.CheckName(leaf.Subject.CommonName) != nil {
		return "", refuse(http.StatusForbidden, machineapi.CodeForbidden, "the certificate is not of the role %s", CallerRole)
	}
	return leaf.Subject.CommonName, nil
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
