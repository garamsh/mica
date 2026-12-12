package machines

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"

	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// Egress is hostd's egress component, which gives the host's egress gateway its table (ADR 0081
// item 10).
type Egress interface {
	// SetSecrets replaces the secrets the gateway may put in, whole.
	SetSecrets(ctx context.Context, secrets []egressapi.Secret) error
	// Keys returns the public keys of the private keys the gateway holds, which a caller seals a
	// secret's value to (naru ADR 0104 item 2).
	Keys(ctx context.Context) ([]egressapi.Key, error)
}

// gatewayKeys are the gateway's keys as the Machine API answers them, ordered by ID: none on a
// host with no gateway, so every secret's PUT is refused there (naru ADR 0104 item 11). A gateway
// that does not answer is 503.
func (s *Server) gatewayKeys(ctx context.Context) ([]machineapi.GatewayKey, error) {
	out := []machineapi.GatewayKey{}
	if s.o.Egress == nil {
		return out, nil
	}
	keys, err := s.o.Egress.Keys(ctx)
	if err != nil {
		s.o.Log.Warn("cannot read the egress gateway's keys", "err", err.Error())
		return nil, refuse(http.StatusServiceUnavailable, machineapi.CodeUnavailable, "the host's egress gateway does not answer its keys")
	}
	for _, k := range keys {
		out = append(out, machineapi.NewGatewayKey(k.PublicKey))
	}
	slices.SortFunc(out, func(a, b machineapi.GatewayKey) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// gateway is the host API's gateway of the Machine: its id, its gateway hosts and its bindings,
// each secret named with the Machine's caller, the only caller whose secrets it binds.
func gateway(m *machine) *hostapi.Gateway {
	g := &hostapi.Gateway{ID: m.ID, Hosts: slices.Clone(m.Spec.GatewayHosts)}
	for _, b := range m.Spec.SecretBindings {
		g.Bindings = append(g.Bindings, hostapi.GatewayBinding{Placeholder: b.Placeholder, Caller: m.Caller, Secret: b.Secret})
	}
	return g
}

// giveSecrets gives the gateway the secrets some Machine of the records binds, and only those, when
// they differ from the last it took. A secret deleted leaves the set, so the gateway no longer holds
// its value and refuses the requests of the Machines that bind it (ADR 0081 item 9).
func (s *Server) giveSecrets(ctx context.Context) error {
	if s.o.Egress == nil {
		return nil
	}
	s.mu.Lock()
	bound := map[string]*secret{}
	for _, m := range s.rec.Machines {
		for _, b := range m.Spec.SecretBindings {
			k := key(m.Caller, b.Secret)
			if sc := s.rec.Secrets[k]; sc != nil {
				bound[k] = sc
			}
		}
	}
	set := make([]egressapi.Secret, 0, len(bound))
	for _, k := range slices.Sorted(maps.Keys(bound)) {
		set = append(set, egressSecret(bound[k]))
	}
	given := s.givenSecrets
	s.mu.Unlock()
	if given != nil && reflect.DeepEqual(set, given) {
		return nil
	}
	if err := s.o.Egress.SetSecrets(ctx, set); err != nil {
		return err
	}
	s.mu.Lock()
	s.givenSecrets = set
	s.mu.Unlock()
	return nil
}

// unboundSecret is why the Machine's microVM cannot be made for want of a secret it binds, one its
// caller no longer holds, or "" when it holds them all.
func (s *Server) unboundSecret(m *machine) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, b := range m.Spec.SecretBindings {
		if s.rec.Secrets[key(m.Caller, b.Secret)] == nil {
			return "waiting for the secret " + b.Secret + " it binds, which was deleted, to be put again"
		}
	}
	return ""
}

// egressSecret is the secret as the gateway takes it: every field the caller put, its sealed value
// and an OAuth client's sealed secret among them, which hostd cannot open (naru ADR 0104 item 7).
func egressSecret(sc *secret) egressapi.Secret {
	out := egressapi.Secret{
		SecretRef: egressapi.SecretRef{Caller: sc.Caller, Name: sc.Name},
		Hosts:     slices.Clone(sc.Hosts), Sealed: sc.Sealed, KeyID: sc.KeyID,
		Body: sc.Body, Query: sc.Query, Provider: sc.Provider,
	}
	if a := sc.GitHubApp; a != nil {
		out.GitHubApp = &egressapi.GitHubApp{AppID: a.AppID, InstallationID: a.InstallationID, API: a.API}
	}
	if o := sc.OAuthRefresh; o != nil {
		out.OAuth = &egressapi.OAuthRefresh{
			TokenURL: o.TokenURL, ClientID: o.ClientID, ClientAuth: o.ClientAuth,
			SealedClientSecret: o.SealedClientSecret, Scope: o.Scope,
		}
	}
	if l := sc.LLM; l != nil {
		out.LLM = &egressapi.LLM{Provider: l.Provider, AllowedModels: slices.Clone(l.AllowedModels)}
		if l.Limits != nil {
			out.LLM.Limits = egressapi.LLMLimits{RequestsPerMinute: l.Limits.RequestsPerMinute, TokensPerDay: l.Limits.TokensPerDay}
		}
	}
	return out
}
