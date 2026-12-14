package machines

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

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
	// Records returns the records the gateway made after the host's sequence after, and forgets
	// those up to it, which the reader keeps (naru ADR 0104 item 10).
	Records(id string, after int64) (string, []egressapi.Record, error)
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

// takeRecords appends the records the gateway made after the cursor the records file holds to the
// logs of the Machines' callers, as use events, and moves the cursor in the same write. A write that
// fails leaves the cursor, so the next pass reads the same records again. A record of a Machine the
// records do not hold is dropped, and a gap in the host's sequence, records the host dropped past
// its most before they were read, is logged with how many (naru ADR 0117 item 4).
func (s *Server) takeRecords() error {
	if s.o.Egress == nil {
		return nil
	}
	s.mu.Lock()
	stored, ledger := s.rec.EgressCursor, s.rec.EgressLedger
	cursor := stored
	s.mu.Unlock()
	id, recs, err := s.o.Egress.Records(ledger, cursor)
	if err != nil {
		return err
	}
	if ledger != "" && id != ledger {
		// The host's egress file was lost and its ledger made anew, which numbers from 1: it answered from
		// its start (naru ADR 0117 item 4).
		s.o.Log.Warn("the egress ledger is another than the one read", "was", ledger, "now", id)
		cursor = 0
	}
	if len(recs) == 0 && id == ledger {
		return nil
	}
	if len(recs) > 0 && recs[0].Seq > cursor+1 {
		first := recs[0].Seq
		s.o.Log.Warn("the egress records the host dropped past its most were not read", "lost", first-cursor-1, "after", cursor, "next", first)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rec.EgressCursor != stored || s.rec.EgressLedger != ledger {
		return nil
	}
	byID := map[string]*machine{}
	for _, m := range s.rec.Machines {
		byID[m.ID] = m
	}
	now := s.o.Now().UTC()
	touched := map[string]bool{}
	for _, rec := range recs {
		if m := byID[recordMachine(rec)]; m != nil {
			if ev, ok := useEvent(rec, m, now); ok {
				s.appendEvent(m.Caller, ev)
				touched[m.Caller] = true
			}
		}
	}
	for c := range touched {
		s.trimLog(c, now)
	}
	s.rec.EgressLedger = id
	s.rec.EgressCursor = 0
	if len(recs) > 0 {
		s.rec.EgressCursor = recs[len(recs)-1].Seq
	}
	return s.save()
}

// recordMachine is the id of the Machine the record is of.
func recordMachine(rec egressapi.Record) string {
	switch {
	case rec.SecretUse != nil:
		return rec.SecretUse.Workspace
	case rec.SealFailure != nil:
		return rec.SealFailure.Workspace
	case rec.LLMUsage != nil:
		return rec.LLMUsage.Workspace
	case rec.LLMLimit != nil:
		return rec.LLMLimit.Workspace
	}
	return ""
}

// useEvent is the record as the event of the Machine's caller's log, false for a kind it does not
// know. The event holds what the record holds, never a value.
func useEvent(rec egressapi.Record, m *machine, at time.Time) (machineapi.Event, bool) {
	ev := machineapi.Event{Machine: m.Name, ID: m.ID, Status: m.Status, Time: at}
	switch {
	case rec.SecretUse != nil:
		u := rec.SecretUse
		ev.Type, ev.Secret, ev.Host, ev.Minute, ev.Count = machineapi.EventSecretUse, u.Secret.Name, u.Host, &u.Minute, u.Count
	case rec.SealFailure != nil:
		f := rec.SealFailure
		ev.Type, ev.Secret, ev.Reason, ev.At = machineapi.EventSealFailure, f.Secret.Name, f.Reason, &f.At
	case rec.LLMUsage != nil:
		u := rec.LLMUsage
		ev.Type, ev.Secret, ev.Model, ev.Minute = machineapi.EventLLMUsage, u.Secret.Name, u.Model, &u.Minute
		ev.Requests, ev.InputTokens, ev.OutputTokens, ev.Refused = u.Requests, u.InputTokens, u.OutputTokens, u.Refused
	case rec.LLMLimit != nil:
		l := rec.LLMLimit
		ev.Type, ev.Secret, ev.Model, ev.Limit, ev.At = machineapi.EventLLMLimit, l.Secret.Name, l.Model, l.Limit, &l.At
		if !l.RetryAfter.IsZero() {
			ev.RetryAfter = &l.RetryAfter
		}
	default:
		return machineapi.Event{}, false
	}
	return ev, true
}
