package machines_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/orchapi"
	"github.com/garamsh/mvmd/orch/internal/machines"
)

// The sealed values of the tests' secrets, which only a host running a Machine that binds them may
// be given, and no log line or event may hold. Orch checks their form only: it cannot open them.
var (
	boundValue   = sealedOf("ghp_BOUND_7c1e")
	clientSecret = sealedOf("cs_BOUND_93ad")
	unboundValue = sealedOf("ghp_UNBOUND_40f2")
	otherValue   = sealedOf("ghp_OTHER_c55b")
	refreshValue = sealedOf("rt_BOUND_11aa")
)

// placeOnly runs a pass in which the host's answer is a stale one, so the Machines are placed there
// and none is created.
func (r *rig) placeOnly(host string) {
	r.t.Helper()
	r.hosts.Stale(host, true)
	r.pass()
	r.hosts.Stale(host, false)
	require.Empty(r.t, r.hosts.Creates(host), "the setup: nothing is created on a stale answer")
}

// putSecrets gives garam the secrets github (fixed, both opt-ins) and oauth (oauthRefresh), which a
// Machine binds, and unused, which none does, and functions a github of its own.
func (r *rig) putSecrets() {
	r.t.Helper()
	r.addKey()
	for _, s := range []struct {
		caller, name string
		req          machineapi.SecretRequest
	}{
		{"garam", "github", machineapi.SecretRequest{Sealed: boundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}, Body: true, Query: true}},
		{"garam", "oauth", machineapi.SecretRequest{Sealed: refreshValue, KeyID: testKeyID, Hosts: []string{"example.com"}, Provider: machineapi.ProviderOAuthRefresh,
			OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid", ClientAuth: machineapi.ClientAuthBasic,
				SealedClientSecret: clientSecret, Scope: "repo"}}},
		{"garam", "unused", machineapi.SecretRequest{Sealed: unboundValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}}},
		{"functions", "github", machineapi.SecretRequest{Sealed: otherValue, KeyID: testKeyID, Hosts: []string{"api.github.com"}}},
	} {
		_, _, err := r.svc.PutSecret(r.t.Context(), s.caller, s.name, s.req)
		require.NoError(r.t, err)
	}
}

// binding is spec binding garam's github and oauth.
func binding() machineapi.Spec {
	s := spec()
	s.GatewayHosts = []string{"api.github.com", "example.com"}
	s.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GITHUB_PLACEHOLDER", Secret: "github"}, {Placeholder: "OAUTH_PLACEHOLDER", Secret: "oauth"}}
	return s
}

// bound are garam's github and oauth as a host's gateway is given them, every field carried.
func bound() []hostapi.GatewaySecret {
	return []hostapi.GatewaySecret{
		{Caller: "garam", Name: "github", Hosts: []string{"api.github.com"}, Sealed: hostapi.SecretValue(boundValue), KeyID: testKeyID, Body: true, Query: true},
		{Caller: "garam", Name: "oauth", Hosts: []string{"example.com"}, Sealed: hostapi.SecretValue(refreshValue), KeyID: testKeyID, Provider: machineapi.ProviderOAuthRefresh,
			OAuthRefresh: &hostapi.GatewayOAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid", ClientAuth: machineapi.ClientAuthBasic,
				SealedClientSecret: hostapi.SecretValue(clientSecret), Scope: "repo"}},
	}
}

// holds reports whether any set the host was given holds one of values.
func (r *rig) holds(host string, values ...string) bool {
	for _, set := range r.hosts.Secrets(host) {
		for _, sc := range set.Secrets {
			for _, v := range values {
				if string(sc.Sealed) == v || sc.OAuthRefresh != nil && string(sc.OAuthRefresh.SealedClientSecret) == v {
					return true
				}
			}
		}
	}
	return false
}

// last is the last set the host was given.
func (r *rig) last(host string) hostapi.GatewaySecrets {
	r.t.Helper()
	sets := r.hosts.Secrets(host)
	require.NotEmpty(r.t, sets, "%s was given a set", host)
	return sets[len(sets)-1]
}

func TestGateway_AHostIsGivenTheSecretsItsMachinesBindAndNoOther(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib), ungated("h-c", 16*gib))
	r.putSecrets()
	m := r.create("web", binding())
	r.pass()

	require.Equal(t, "h-a", r.record("web").Binding.Host)
	assert.Equal(t, "running", r.hosts.MicroVMs("h-a")["m-"+m.ID+"-1"].State,
		"the host held the secrets before the create, which a host refuses otherwise")
	assert.Equal(t, bound(), r.last("h-a").Secrets)
	assert.Positive(t, r.last("h-a").Revision)
	creates := r.hosts.Creates("h-a")
	require.Len(t, creates, 1)
	assert.Equal(t, &hostapi.Gateway{ID: m.ID, Hosts: []string{"api.github.com", "example.com"}, Bindings: []hostapi.GatewayBinding{
		{Placeholder: "GITHUB_PLACEHOLDER", Caller: "garam", Secret: "github"}, {Placeholder: "OAUTH_PLACEHOLDER", Caller: "garam", Secret: "oauth"},
	}}, creates[0].Gateway, "the create carries the Machine's gateway")

	assert.Equal(t, []hostapi.GatewaySecret{}, r.last("h-b").Secrets, "a gateway host running no Machine that binds is given an empty set")
	assert.False(t, r.holds("h-b", boundValue, clientSecret, unboundValue, otherValue), "and never a value")
	assert.Empty(t, r.hosts.Secrets("h-c"), "a host with no gateway is given nothing")
	assert.False(t, r.holds("h-a", unboundValue, otherValue), "a secret no Machine of the host binds, the same name of another caller's among them, is not given")
}

func TestGateway_AMachineWithoutBindingsIsCreatedWithAGatewayOfItsIDAlone(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	m := r.create("web", spec())
	r.pass()
	creates := r.hosts.Creates("h-a")
	require.Len(t, creates, 1)
	assert.Equal(t, &hostapi.Gateway{ID: m.ID}, creates[0].Gateway)
	assert.Equal(t, []hostapi.GatewaySecret{}, r.last("h-a").Secrets)
}

func TestGateway_EachPassGivesTheSetAtTheStoresRevisionThen(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	first := r.last("h-a").Revision
	_, _, err := r.svc.PutSecret(t.Context(), "garam", "github", machineapi.SecretRequest{Sealed: rotated, KeyID: testKeyID, Hosts: []string{"api.github.com"}})
	require.NoError(t, err)
	r.pass()
	assert.Greater(t, r.last("h-a").Revision, first, "a later read is a later revision")
	assert.Equal(t, hostapi.SecretValue(rotated), r.last("h-a").Secrets[0].Sealed, "a changed value reaches the host at the next pass")
}

func TestGateway_AHostLosesTheValuesOnceNoMachineOfItsBindsThem(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	require.Equal(t, bound(), r.last("h-a").Secrets)

	_, err := r.svc.Delete(t.Context(), "garam", "web")
	require.NoError(t, err)
	for range 3 {
		r.pass()
	}
	_, _, err = r.store.Machine(t.Context(), "garam", "web")
	require.ErrorIs(t, err, machines.ErrNotFound, "the setup: the Machine is gone")
	assert.Equal(t, []hostapi.GatewaySecret{}, r.last("h-a").Secrets)
}

func TestGateway_ADeletedSecretLeavesTheSet(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	require.NoError(t, r.svc.DeleteSecret(t.Context(), "garam", "github"))
	r.pass()
	assert.Equal(t, bound()[1:], r.last("h-a").Secrets)
}

func TestGateway_AMoveGivesTheTargetTheSecretsBeforeItsCreateAndTheSourceLosesThem(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	r.putSecrets()
	m := r.create("web", binding())
	r.pass()
	require.Equal(t, "h-a", r.record("web").Binding.Host)
	require.False(t, r.holds("h-b", boundValue), "the setup: the target holds nothing")

	r.move(orchapi.MoveRequest{})
	r.pass()
	rec := r.record("web")
	assert.Nil(t, rec.Move, "the move ended in one pass: the target held the secrets before its create and its start")
	assert.Equal(t, "running", r.hosts.MicroVMs("h-b")["m-"+m.ID+"-2"].State)
	assert.Equal(t, bound(), r.last("h-b").Secrets)
	assert.Equal(t, bound(), r.last("h-a").Secrets, "the source held them while the Machine ran there")

	r.pass()
	assert.Equal(t, []hostapi.GatewaySecret{}, r.last("h-a").Secrets, "the source loses them once the Machine left")
	assert.Equal(t, bound(), r.last("h-b").Secrets)
}

func TestGateway_AMoveWaitsOnATargetThatDidNotTakeTheSecrets(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	r.hosts.RefuseSecrets("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Message: "the gateway did not take the secrets"})
	r.move(orchapi.MoveRequest{})
	require.Error(t, r.rec.Reconcile(t.Context()))

	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Contains(t, rec.Move.Reason, "the move waits to create the Machine on the target: waiting for the host h-b to take the secrets the Machine binds")
	assert.Empty(t, r.hosts.Creates("h-b"), "the target was asked no create")

	r.hosts.RefuseSecrets("h-b", nil)
	r.pass()
	assert.Nil(t, r.record("web").Move, "control: the move ends once the target takes them")
}

func TestGateway_AHostThatDidNotTakeTheSecretsIsAskedNoCreateOfAMachineThatBinds(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.hosts.RefuseSecrets("h-a", errors.New("host h-a does not answer"))
	r.create("web", binding())
	r.create("plain", spec())
	require.Error(t, r.rec.Reconcile(t.Context()))

	creates := r.hosts.Creates("h-a")
	require.Len(t, creates, 1, "control: a Machine that binds nothing is created")
	assert.Equal(t, r.record("plain").Binding.MicroVM(r.record("plain").ID), creates[0].Name)
	web := r.record("web").Status
	assert.Equal(t, machineapi.PhasePending, web.Phase)
	assert.Equal(t, "waiting for the host h-a to take the secrets the Machine binds", web.Reason, "the Machine says why it waits")

	r.hosts.RefuseSecrets("h-a", nil)
	r.pass()
	assert.Equal(t, machineapi.PhaseRunning, r.record("web").Status.Phase, "control: it is created once the host takes them")
}

func TestGateway_AMachineThatBindsOnAHostThatLostItsGatewayIsPendingWithItsReason(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.create("web", binding())
	r.placeOnly("h-a")
	r.hosts.Gateway("h-a", false)
	r.pass()

	web := r.record("web")
	require.NotNil(t, web.Binding, "the setup: the Machine was placed on the host while it ran a gateway")
	assert.Empty(t, r.hosts.Creates("h-a"), "no create is asked of the host")
	assert.Equal(t, machineapi.PhasePending, web.Status.Phase)
	assert.Equal(t, "the host h-a runs no egress gateway, so it cannot be given the secrets the Machine binds", web.Status.Reason)
}

func TestGateway_AMachineIsPlacedOnlyOnAHostThatRunsAGateway(t *testing.T) {
	r := newRig(t, ungated("h-a", 64*gib), host("h-b", 32*gib))
	r.create("plain", spec())
	r.pass()

	plain := r.record("plain")
	require.NotNil(t, plain.Binding)
	assert.Equal(t, "h-b", plain.Binding.Host, "not h-a, which has more memory left but no gateway")
	assert.Empty(t, r.hosts.Creates("h-a"))
	assert.Equal(t, machineapi.PhaseRunning, plain.Status.Phase, "control: it is created on the host that runs a gateway")
}

func TestGateway_AMachineWaitsWhileNoHostRunsAGatewayAndIsCreatedOnceOneDoes(t *testing.T) {
	r := newRig(t, ungated("h-a", 64*gib))
	r.create("plain", spec())
	r.pass()
	r.pass()

	plain := r.record("plain")
	assert.Nil(t, plain.Binding, "the Machine is not placed on a host with no gateway")
	assert.Empty(t, r.hosts.Creates("h-a"), "and its create is never asked, on any pass")
	assert.Equal(t, machineapi.PhasePending, plain.Status.Phase)
	assert.Equal(t, "no host runs an egress gateway", plain.Status.Reason)
	assert.Equal(t, "no host runs an egress gateway: none on h-a", plain.OperatorReason, "the operator reads the hosts")

	r.hosts.Gateway("h-a", true)
	r.pass()
	assert.Equal(t, machineapi.PhaseRunning, r.record("plain").Status.Phase, "control: the same Machine is placed and created once the host runs a gateway")
	assert.Len(t, r.hosts.Creates("h-a"), 1)
}

func TestGateway_AMachineBoundToAHostThatLostItsGatewayWaitsWithoutACreate(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.create("plain", spec())
	r.placeOnly("h-a")
	r.hosts.Gateway("h-a", false)
	r.pass()
	r.pass()

	plain := r.record("plain")
	require.NotNil(t, plain.Binding, "the setup: the Machine was placed while the host ran a gateway")
	assert.Empty(t, r.hosts.Creates("h-a"), "the host's create, which it refuses 501, is never asked")
	assert.Equal(t, machineapi.PhasePending, plain.Status.Phase)
	assert.Equal(t, "its host runs no egress gateway, so the Machine cannot be created there", plain.Status.Reason)
	assert.Equal(t, "the host h-a runs no egress gateway (mvm-hostd --machine-gateway), so the Machine cannot be created there", plain.OperatorReason)

	r.hosts.Gateway("h-a", true)
	r.pass()
	assert.Equal(t, machineapi.PhaseRunning, r.record("plain").Status.Phase, "control: it is created once the host runs a gateway again")
	assert.Len(t, r.hosts.Creates("h-a"), 1)
}

// oauth is garam's oauth, as putSecrets puts it.
func oauth() machineapi.SecretRequest {
	return machineapi.SecretRequest{Sealed: refreshValue, KeyID: testKeyID, Hosts: []string{"example.com"}, Provider: machineapi.ProviderOAuthRefresh,
		OAuthRefresh: &machineapi.OAuthRefresh{TokenURL: "https://auth.example/token", ClientID: "cid", ClientAuth: machineapi.ClientAuthBasic,
			SealedClientSecret: clientSecret, Scope: "repo"}}
}

func TestGateway_AMachineWhoseSecretWasDeletedBeforeItsCreateWaitsForTheSecret(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	r.create("web", binding())
	require.NoError(t, r.svc.DeleteSecret(t.Context(), "garam", "oauth"))
	r.pass()

	rec := r.record("web")
	assert.Equal(t, machineapi.PhasePending, rec.Status.Phase, "the Machine waits")
	assert.Equal(t, "waiting for the secret oauth it binds, which was deleted, to be put again", rec.Status.Reason)
	assert.Empty(t, r.hosts.Creates("h-a"), "its host is asked no create the gateway would refuse")

	_, _, err := r.svc.PutSecret(t.Context(), "garam", "oauth", oauth())
	require.NoError(t, err)
	r.pass()
	assert.Equal(t, machineapi.PhaseRunning, r.record("web").Status.Phase, "control: it is created once the secret is put again")
}

func TestGateway_AMoveWaitsForASecretDeletedBeforeTheTargetsCreate(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	require.NoError(t, r.svc.DeleteSecret(t.Context(), "garam", "oauth"))
	r.move(orchapi.MoveRequest{})
	r.pass()

	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Contains(t, rec.Move.Reason, "waiting for the secret oauth it binds, which was deleted")
	assert.Empty(t, r.hosts.Creates("h-b"), "the target was asked no create")

	_, _, err := r.svc.PutSecret(t.Context(), "garam", "oauth", oauth())
	require.NoError(t, err)
	r.pass()
	assert.Nil(t, r.record("web").Move, "control: the move ends once the secret is put again")
}

func TestGateway_AMoveWaitsToStartOnATargetThatDidNotTakeTheSecrets(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	r.putSecrets()
	m := r.create("web", binding())
	r.pass()
	r.move(orchapi.MoveRequest{})
	// The leader dies at the commit: the target holds its never-started copy.
	k := &killing{Store: r.store, n: 5}
	old := machines.NewReconciler(machines.ReconcilerConfig{Store: k, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet})
	require.ErrorIs(t, old.Reconcile(t.Context()), errKilled)
	require.Equal(t, machines.MoveCreated, r.record("web").Move.Step, "the setup: the target's copy is made")
	target := "m-" + m.ID + "-2"
	require.Equal(t, "created", r.hosts.MicroVMs("h-b")[target].State)

	r.hosts.RefuseSecrets("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Message: "the gateway did not take the secrets"})
	require.Error(t, r.rec.Reconcile(t.Context()))
	rec := r.record("web")
	require.NotNil(t, rec.Move)
	assert.Contains(t, rec.Move.Reason, "the move waits to start the Machine on the target: waiting for the host h-b to take the secrets the Machine binds")
	assert.Equal(t, "created", r.hosts.MicroVMs("h-b")[target].State, "the target's copy is not started")

	r.hosts.RefuseSecrets("h-b", nil)
	r.pass()
	assert.Nil(t, r.record("web").Move, "control: the move ends once the target takes them")
	assert.Equal(t, "running", r.hosts.MicroVMs("h-b")[target].State)
}

func TestGateway_AnotherCallersMachineBindsItsOwnSecretOfTheSameName(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib))
	r.putSecrets()
	theirs := spec()
	theirs.GatewayHosts = []string{"api.github.com"}
	theirs.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GITHUB_PLACEHOLDER", Secret: "github"}}
	m, _, err := r.svc.Create(t.Context(), "functions", "web", theirs)
	require.NoError(t, err)
	r.pass()

	creates := r.hosts.Creates("h-a")
	require.Len(t, creates, 1)
	assert.Equal(t, &hostapi.Gateway{ID: m.ID, Hosts: []string{"api.github.com"},
		Bindings: []hostapi.GatewayBinding{{Placeholder: "GITHUB_PLACEHOLDER", Caller: "functions", Secret: "github"}}}, creates[0].Gateway,
		"the binding names the Machine's caller")
	assert.Equal(t, []hostapi.GatewaySecret{{Caller: "functions", Name: "github", Hosts: []string{"api.github.com"}, Sealed: hostapi.SecretValue(otherValue), KeyID: testKeyID}}, r.last("h-a").Secrets,
		"the host is given that caller's secret, and not garam's of the same name")
}

func TestGateway_NoLogLineAndNoEventHoldsAValue(t *testing.T) {
	r := newRig(t, host("h-a", 64*gib), host("h-b", 32*gib))
	var log bytes.Buffer
	r.rec = machines.NewReconciler(machines.ReconcilerConfig{
		Store: r.store, Hosts: r.hosts, Clock: r.clock, Reserve: machines.Reserve{CPU: 1, Memory: 2 * gib}, Fleet: r.fleet,
		Log: slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	r.putSecrets()
	r.create("web", binding())
	r.pass()
	r.hosts.RefuseSecrets("h-a", &hostapi.Error{Status: http.StatusServiceUnavailable, Message: "the gateway did not take the secrets"})
	err := r.rec.Reconcile(t.Context())
	require.Error(t, err)
	r.move(orchapi.MoveRequest{})
	r.hosts.RefuseSecrets("h-b", &hostapi.Error{Status: http.StatusServiceUnavailable, Message: "the gateway did not take the secrets"})
	moveErr := r.rec.Reconcile(t.Context())

	text := log.String() + err.Error()
	if moveErr != nil {
		text += moveErr.Error()
	}
	page, perr := r.svc.Events(t.Context(), "garam", "")
	require.NoError(t, perr)
	r.fleet.mu.Lock()
	events, jerr := json.Marshal([]any{r.fleet.events, page, r.record("web")})
	r.fleet.mu.Unlock()
	require.NoError(t, jerr)
	text += string(events)
	assert.Contains(t, text, "h-a", "control: the refusal was reported")
	for _, v := range []string{boundValue, clientSecret, unboundValue, otherValue, refreshValue} {
		assert.False(t, strings.Contains(text, v), "a log line, error or event holds the value %s", v)
	}
}
