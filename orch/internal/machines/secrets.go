package machines

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// Secret is a secret as orch stores it, under /naru/orch/secrets/<caller>/<name>: its value, which
// no answer holds, the hosts the egress gateway may put it in a request to (ADR 0081 item 6), its
// opt-ins and its provider (ADR 0083). The fields of the request are stored under their own names,
// so a secret stored before release 6 reads as one of a fixed provider with the opt-ins off.
type Secret struct {
	Caller string `json:"caller"`
	Name   string `json:"name"`
	machineapi.SecretRequest
}

// Answer is the secret as the API answers it: its value and client secret Redacted.
func (s Secret) Answer() machineapi.Secret { return s.SecretRequest.Answer(s.Name) }

func (s *service) PutSecret(ctx context.Context, caller, name string, r machineapi.SecretRequest) (machineapi.Secret, bool, error) {
	if err := machineapi.CheckName(name); err != nil {
		return machineapi.Secret{}, false, &machineapi.FieldError{Field: "name", Problem: "is not a DNS label"}
	}
	if err := r.Check(); err != nil {
		return machineapi.Secret{}, false, err
	}
	sc := Secret{Caller: caller, Name: name, SecretRequest: r.Clone()}
	created, err := s.store.PutSecret(ctx, sc, func(stored *Secret) error {
		if stored == nil {
			return nil
		}
		return r.CheckReplace(caller, name, stored.SecretRequest)
	})
	if errors.Is(err, ErrGatewayKeyNotFound) {
		return machineapi.Secret{}, false, r.CheckKey(nil)
	}
	if err != nil {
		return machineapi.Secret{}, false, err
	}
	return sc.Answer(), created, nil
}

func (s *service) Secret(ctx context.Context, caller, name string) (machineapi.Secret, error) {
	sc, err := s.store.Secret(ctx, caller, name)
	if err != nil {
		return machineapi.Secret{}, notFound(err, "secret", name)
	}
	return sc.Answer(), nil
}

func (s *service) Secrets(ctx context.Context, caller string) ([]machineapi.Secret, error) {
	all, err := s.store.Secrets(ctx, caller)
	if err != nil {
		return nil, err
	}
	out := make([]machineapi.Secret, len(all))
	for i, sc := range all {
		out[i] = sc.Answer()
	}
	return out, nil
}

func (s *service) DeleteSecret(ctx context.Context, caller, name string) error {
	return notFound(s.store.DeleteSecret(ctx, caller, name), "secret", name)
}

// checkBindings refuses, with ErrSecretNotFound, a spec that binds a secret the caller has not. A
// secret deleted after the check leaves the binding, as a delete after the create would: the
// gateway refuses a request that needs a secret it lacks (ADR 0081 item 9).
func (s *service) checkBindings(ctx context.Context, caller string, spec machineapi.Spec) error {
	if len(spec.SecretBindings) == 0 {
		return nil
	}
	held, err := s.store.Secrets(ctx, caller)
	if err != nil {
		return err
	}
	for i, b := range spec.SecretBindings {
		if !slices.ContainsFunc(held, func(sc Secret) bool { return sc.Name == b.Secret }) {
			return fmt.Errorf("%w: spec.secretBindings[%d].secret: %s", ErrSecretNotFound, i, b.Secret)
		}
	}
	return nil
}

func (s *service) GatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error) {
	return s.store.GatewayKeys(ctx)
}

func (s *service) AddGatewayKey(ctx context.Context, pem []byte) (machineapi.GatewayKey, bool, error) {
	pub, err := sealed.ParsePublicKey(pem)
	if err != nil {
		return machineapi.GatewayKey{}, false, &machineapi.FieldError{Field: "publicKey", Problem: err.Error()}
	}
	k := machineapi.NewGatewayKey(pub)
	created, err := s.store.PutGatewayKey(ctx, k)
	return k, created, err
}

func (s *service) DeleteGatewayKey(ctx context.Context, id string) error {
	return notFound(s.store.DeleteGatewayKey(ctx, id), "gateway key", id)
}
