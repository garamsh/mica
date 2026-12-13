package machineapifake

import (
	"errors"
	"maps"
	"net/http"
	"slices"

	"github.com/garamsh/mvmd/lib/machineapi"
)

// unquoted is a refusal of a secret's body without the decoder's words, which may quote a part of
// the value.
func unquoted(err error) error {
	var r *refusal
	if errors.As(err, &r) && r.status == http.StatusBadRequest {
		return refuse(http.StatusBadRequest, machineapi.CodeInvalid, "the body is not the operation's JSON")
	}
	return err
}

func (f *Fake) putSecret(caller, name string, r machineapi.SecretRequest) (machineapi.Secret, bool, error) {
	if err := machineapi.CheckName(name); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "name: %v", err)
	}
	if err := r.Check(); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	if err := r.CheckKey(f.o.GatewayKeys); err != nil {
		return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.account(caller)
	stored, held := a.secrets[name]
	if held {
		if err := r.CheckReplace(caller, name, stored); err != nil {
			return machineapi.Secret{}, false, refuse(http.StatusUnprocessableEntity, machineapi.CodeInvalid, "%v", err)
		}
	}
	a.secrets[name] = r.Clone()
	return r.Answer(name), !held, nil
}

func (f *Fake) secret(caller, name string) (machineapi.Secret, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.account(caller).secrets[name]
	if !ok {
		return machineapi.Secret{}, refuse(http.StatusNotFound, machineapi.CodeNotFound, "no secret %s", name)
	}
	return r.Answer(name), nil
}

func (f *Fake) secrets(caller string) machineapi.SecretList {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.account(caller)
	l := machineapi.SecretList{Secrets: []machineapi.Secret{}}
	for _, n := range slices.Sorted(maps.Keys(a.secrets)) {
		l.Secrets = append(l.Secrets, a.secrets[n].Answer(n))
	}
	return l
}

func (f *Fake) deleteSecret(caller, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.account(caller)
	if _, ok := a.secrets[name]; !ok {
		return refuse(http.StatusNotFound, machineapi.CodeNotFound, "no secret %s", name)
	}
	delete(a.secrets, name)
	return nil
}
