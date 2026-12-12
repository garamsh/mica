package machines

import (
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// secret is a caller's secret as it was put: its value sealed to a gateway key, which hostd cannot
// open and no answer holds (naru ADR 0104), the hosts the egress gateway may put it in a request to
// (ADR 0081 item 6), its opt-ins and its provider (ADR 0083).
type secret struct {
	Caller string `json:"caller"`
	Name   string `json:"name"`
	machineapi.SecretRequest
}

func (sc *secret) read() machineapi.Secret { return sc.Answer(sc.Name) }

// unquoted answers a body the decoder refused without the decoder's words, which can quote the
// value the body held.
func unquoted(err error) error {
	var r *refusal
	if errors.As(err, &r) && r.status == http.StatusBadRequest {
		return refuse(http.StatusBadRequest, machineapi.CodeInvalid, "the body is not the operation's JSON")
	}
	return err
}

// putSecret takes the caller's secret whose value is sealed to one of keys, the gateway's (naru ADR
// 0104 item 6). A PUT that changes a field the seal binds while it carries the sealed bytes the
// secret holds is 422: the seal would not open at the gateway.
func (s *Server) putSecret(caller, name string, r machineapi.SecretRequest, keys []machineapi.GatewayKey) (machineapi.Secret, bool, error) {
	if err := machineapi.CheckName(name); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "name: %v", err)
	}
	if err := r.Check(); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if err := r.CheckKey(keys); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(caller, name)
	stored := s.rec.Secrets[k]
	held := stored != nil
	if held {
		if err := r.CheckReplace(caller, name, stored.SecretRequest); err != nil {
			return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
		}
	}
	sc := &secret{Caller: caller, Name: name, SecretRequest: r.Clone()}
	s.rec.Secrets[k] = sc
	if err := s.save(); err != nil {
		return machineapi.Secret{}, false, err
	}
	return sc.read(), !held, nil
}

func (s *Server) secret(caller, name string) (machineapi.Secret, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.rec.Secrets[key(caller, name)]
	if sc == nil {
		return machineapi.Secret{}, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no secret %s", name)
	}
	return sc.read(), nil
}

func (s *Server) secrets(caller string) machineapi.SecretList {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := machineapi.SecretList{Secrets: []machineapi.Secret{}}
	for _, k := range slices.Sorted(maps.Keys(s.rec.Secrets)) {
		if sc := s.rec.Secrets[k]; sc.Caller == caller {
			out.Secrets = append(out.Secrets, sc.read())
		}
	}
	return out
}

// deleteSecret removes the caller's secret. A Machine that binds it keeps the binding, and the
// gateway refuses a request that needs it (ADR 0081 item 9).
func (s *Server) deleteSecret(caller, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := key(caller, name)
	if s.rec.Secrets[k] == nil {
		return refuse(http.StatusNotFound, machineapi.CodeNotFound, "no secret %s", name)
	}
	delete(s.rec.Secrets, k)
	return s.save()
}
