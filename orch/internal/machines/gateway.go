package machines

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
)

// gateway is the host API's gateway of the Machine: its id, its gateway hosts and its bindings,
// each secret named with the Machine's caller, the only caller whose secrets it binds.
func gateway(e *Entry) *hostapi.Gateway {
	g := &hostapi.Gateway{ID: e.ID, Hosts: slices.Clone(e.Spec.GatewayHosts)}
	for _, b := range e.Spec.SecretBindings {
		g.Bindings = append(g.Bindings, hostapi.GatewayBinding{Placeholder: b.Placeholder, Caller: e.Caller, Secret: b.Secret})
	}
	return g
}

// hostsOf are the hosts the Machine is on or is being moved between: its binding's, which is a
// move's source until its commit, and its move's target.
func hostsOf(e *Entry) []string {
	var out []string
	if e.Binding != nil {
		out = append(out, e.Binding.Host)
	}
	if m := e.Move; m != nil && m.Target != nil {
		out = append(out, m.Target.Host)
	}
	return out
}

// giveSecrets gives each host that answers and runs an egress gateway the secrets the Machines on
// it bind, and only those (ADR 0081 items 6 and 10): a host with none is given an empty set, so a
// host whose last such Machine left loses the values. Every host is given its set at the revision
// of the store the secrets were read at. It runs before the pass's host work, so a host holds a
// secret before the create, or a move's create and start, of a Machine that binds it there; a host
// that did not take its set gets neither for such a Machine in this pass (p.given).
func (r *Reconciler) giveSecrets(ctx context.Context, p *pass) error {
	p.given = map[string]bool{}
	var hosts []string
	for _, id := range slices.Sorted(maps.Keys(p.hosts)) {
		if h := p.hosts[id]; h.Answering && h.Gateway && !h.Abandoned {
			hosts = append(hosts, id)
		}
	}
	if len(hosts) == 0 {
		return nil
	}
	all, rev, err := r.cfg.Store.GatewaySecrets(ctx)
	if err != nil {
		return fmt.Errorf("read the secrets: %w", err)
	}
	held := make(map[string]Secret, len(all))
	p.held = map[string]bool{}
	for _, sc := range all {
		held[sc.Caller+"/"+sc.Name] = sc
		p.held[sc.Caller+"/"+sc.Name] = true
	}
	bound := map[string]map[string]bool{}
	for _, e := range p.entries {
		for _, b := range e.Spec.SecretBindings {
			k := e.Caller + "/" + b.Secret
			if _, ok := held[k]; !ok {
				continue
			}
			for _, h := range hostsOf(e) {
				if bound[h] == nil {
					bound[h] = map[string]bool{}
				}
				bound[h][k] = true
			}
		}
	}
	errs := make([]error, len(hosts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i, h := range hosts {
		set := hostapi.GatewaySecrets{Revision: rev, Secrets: []hostapi.GatewaySecret{}}
		for _, k := range slices.Sorted(maps.Keys(bound[h])) {
			set.Secrets = append(set.Secrets, gatewaySecret(held[k]))
		}
		wg.Go(func() {
			if err := r.cfg.Hosts.GiveSecrets(ctx, h, set); err != nil {
				errs[i] = fmt.Errorf("give %s its gateway's secrets at revision %d: %w", h, rev, err)
				return
			}
			mu.Lock()
			p.given[h] = true
			mu.Unlock()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// gatewaySecret is the secret as a host's gateway takes it: every field its caller put, its sealed
// value and an OAuth client's sealed secret among them, which only the gateway opens (ADR 0104).
func gatewaySecret(sc Secret) hostapi.GatewaySecret {
	out := hostapi.GatewaySecret{
		Caller: sc.Caller, Name: sc.Name, Hosts: slices.Clone(sc.Hosts),
		Sealed: hostapi.SecretValue(sc.Sealed), KeyID: sc.KeyID,
		Body: sc.Body, Query: sc.Query, Provider: sc.Provider,
	}
	if a := sc.GitHubApp; a != nil {
		out.GitHubApp = &hostapi.GatewayGitHubApp{AppID: a.AppID, InstallationID: a.InstallationID, API: a.API}
	}
	if o := sc.OAuthRefresh; o != nil {
		out.OAuthRefresh = &hostapi.GatewayOAuthRefresh{
			TokenURL: o.TokenURL, ClientID: o.ClientID, ClientAuth: o.ClientAuth,
			SealedClientSecret: hostapi.SecretValue(o.SealedClientSecret), Scope: o.Scope,
		}
	}
	if l := sc.LLM; l != nil {
		out.LLM = &hostapi.GatewayLLM{Provider: l.Provider, AllowedModels: slices.Clone(l.AllowedModels)}
		if l.Limits != nil {
			out.LLM.RequestsPerMinute, out.LLM.TokensPerDay = l.Limits.RequestsPerMinute, l.Limits.TokensPerDay
		}
	}
	return out
}

// unheldSecret is why e cannot be created for want of a secret it binds, one its caller deleted
// after the create's check (#933): no host's gateway is given it, and a gateway takes no workspace
// that binds a secret it was never given. It is "" when e binds only held secrets, or when the pass
// did not read the secrets, as with no host that runs a gateway.
func (p *pass) unheldSecret(e *Entry) string {
	if p.held == nil {
		return ""
	}
	for _, b := range e.Spec.SecretBindings {
		if !p.held[e.Caller+"/"+b.Secret] {
			return "waiting for the secret " + b.Secret + " it binds, which was deleted, to be put again"
		}
	}
	return ""
}

// ungivenSecrets is why a Machine that binds a secret cannot be created or started on host in this
// pass, or "" when it can or binds none: the host runs no egress gateway, so it is never given the
// secrets, or it did not take its set in this pass.
func (p *pass) ungivenSecrets(spec machineapi.Spec, host string) string {
	switch {
	case len(spec.SecretBindings) == 0 || p.given[host]:
		return ""
	case !p.hosts[host].Gateway:
		return "the host " + host + " runs no egress gateway, so it cannot be given the secrets the Machine binds"
	default:
		return "waiting for the host " + host + " to take the secrets the Machine binds"
	}
}

// ungated reports whether host runs no egress gateway, so cannot create a Machine: every Machine's
// microVM is on no network and leaves through the gateway, and a host started without
// --machine-gateway answers its create 501 (ADR 0112).
func (p *pass) ungated(host string) bool { return !p.hosts[host].Gateway }

// noGateway is the reason a Machine bound to a host with no egress gateway waits, the caller's and
// the operator's, which names the host.
func noGateway(host string) (reason, operatorReason string) {
	return "its host runs no egress gateway, so the Machine cannot be created there",
		"the host " + host + " runs no egress gateway (mvm-hostd --machine-gateway), so the Machine cannot be created there"
}
