package node

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/nodeapi"
)

// recordingAuthz answers what it holds and keeps what it was asked.
type recordingAuthz struct {
	allowed bool
	err     error
	asked   []Access
}

func (a *recordingAuthz) Authorize(_ context.Context, access Access) (bool, error) {
	a.asked = append(a.asked, access)
	return a.allowed, a.err
}

// recordingTokens answers caller for every token but "bad", and for a certificate while it trusts one. It
// keeps what it was asked.
type recordingTokens struct {
	caller Caller
	proof  string
	asked  dpop.Request
	trusts bool
	chain  []*x509.Certificate
}

func (v *recordingTokens) VerifyCertificate(chain []*x509.Certificate) (Caller, error) {
	v.chain = chain
	if !v.trusts {
		return Caller{}, errors.New("no CA signed it")
	}
	return v.caller, nil
}

func (v *recordingTokens) VerifyToken(_ context.Context, proof string, r dpop.Request) (Caller, error) {
	v.proof, v.asked = proof, r
	if r.Token == "bad" {
		return Caller{}, errors.New("does not verify")
	}
	return v.caller, nil
}

func upgrade(token string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "https://node/v1/namespaces/team-a/sandboxes/ws-1/session/v1alpha1/control?role=agent", nil)
	r.TLS = &tls.ConnectionState{}
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	} else {
		r.TLS.PeerCertificates = []*x509.Certificate{{Raw: []byte("alice")}}
	}
	return r
}

func newAuthority(authz *recordingAuthz, credentials CredentialVerifier, pods PodReader) *sessionAuthority {
	return &sessionAuthority{credentials: credentials, authz: authz, pods: newPodPolicy(pods), resource: Resource{Sandbox: testSandbox, PodUID: "uid-1"}, log: testLog()}
}

func TestSessionAuthority_AsksForEachRightAsItsCaller(t *testing.T) {
	caller := Caller{Name: "alice", Source: "oidc", Issuer: "a", Groups: []string{"ops"}, Actor: Actor{Subject: "bot"}}
	authz := &recordingAuthz{allowed: true}
	a := newAuthority(authz, nil, cleanPods())
	p := principalOf(upgrade("t"), caller)

	require.Equal(t, session.Allow, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionRoleAssume, Role: computerv1alpha1.Role_ROLE_PERSON, Fresh: true}))
	require.Equal(t, session.Allow, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionProcess}))
	require.Len(t, authz.asked, 2)
	role, process := authz.asked[0], authz.asked[1]
	assert.Equal(t, caller, role.Caller)
	assert.Equal(t, nodeapi.Action("sandbox.role.assume"), role.Action)
	assert.Equal(t, Resource{Sandbox: testSandbox, PodUID: "uid-1", Role: "person"}, role.Resource)
	assert.True(t, role.Fresh)
	assert.Equal(t, "192.0.2.1:1234", role.RemoteAddress)
	assert.NotEmpty(t, role.RequestID)
	assert.Equal(t, nodeapi.Action("sandbox.process"), process.Action)
	assert.Empty(t, process.Resource.Role)
	assert.False(t, process.Fresh)
	require.Equal(t, session.Allow, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionDeviceControl, Device: "pointer"}))
	require.Len(t, authz.asked, 3)
	assert.Equal(t, nodeapi.Action("sandbox.device.control"), authz.asked[2].Action)
	assert.Equal(t, map[string]string{"device": "pointer"}, authz.asked[2].ActionProperties)

	assert.Equal(t, session.Refuse, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionRoleAssume}), "no role")
	assert.Equal(t, session.Refuse, a.Decide(t.Context(), session.Principal{Name: "alice"}, session.Ask{Action: computerapi.ActionDescribe}), "a principal of no credential")
	assert.Len(t, authz.asked, 3)

	authz.allowed = false
	assert.Equal(t, session.Refuse, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionDescribe}))
	authz.allowed, authz.err = true, errors.New("down")
	assert.Equal(t, session.Unavailable, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionDescribe}))
}

func TestSessionAuthority_LetsNobodyIntoAPodThatCallsMayNotEnter(t *testing.T) {
	a := newAuthority(&recordingAuthz{allowed: true}, nil, nil)
	p := principalOf(upgrade("t"), Caller{Name: "alice"})
	for _, ask := range []session.Ask{
		{Action: computerapi.ActionProcess}, {Action: computerapi.ActionDeviceWatch, Device: "monitor"}, {Action: computerapi.ActionDeviceControl, Device: "keyboard"},
	} {
		assert.NotEqual(t, session.Allow, a.Decide(t.Context(), p, ask), "%s", ask.Action)
	}
	assert.Equal(t, session.Allow, a.Decide(t.Context(), p, session.Ask{Action: computerapi.ActionDescribe}))
}

func TestPrincipalOf_TellsCallersApart(t *testing.T) {
	of := func(c Caller) [2]string {
		p := principalOf(upgrade("t"), c)
		return [2]string{p.Name, p.Actor}
	}
	alice := Caller{Name: "alice", Source: "oidc", Issuer: "https://a", Actor: Actor{Issuer: "x", Subject: "bot"}}
	again := alice
	again.Groups, again.Expires = []string{"ops"}, time.Now()
	assert.Equal(t, of(alice), of(again))
	for what, change := range map[string]func(*Caller){
		"the name":           func(c *Caller) { c.Name = "bob" },
		"the issuer":         func(c *Caller) { c.Issuer = "https://b" },
		"the source":         func(c *Caller) { c.Source = "x509" },
		"the actor":          func(c *Caller) { c.Actor.Subject = "bot-2" },
		"the actor's issuer": func(c *Caller) { c.Actor.Issuer = "y" },
		"no actor":           func(c *Caller) { c.Actor = Actor{} },
	} {
		other := alice
		change(&other)
		assert.NotEqual(t, of(alice), of(other), what)
	}
}

func TestSessionAuthority_RenewsByTheTokenGivenNow(t *testing.T) {
	tokens := &recordingTokens{caller: Caller{Name: "alice", Groups: []string{"new"}, Expires: time.Now().Add(time.Hour)}}
	a := newAuthority(&recordingAuthz{}, tokens, cleanPods())
	p := principalOf(upgrade("old"), Caller{Name: "alice"})

	now, err := a.Renew(t.Context(), p, session.Renewal{Token: "new", Proof: "proof", Nonce: "n1"})
	require.NoError(t, err)
	assert.Equal(t, "proof", tokens.proof)
	assert.Equal(t, dpop.Request{Method: "GET", URL: "https://node/v1/namespaces/team-a/sandboxes/ws-1/session/v1alpha1/control", Token: "new", Nonce: "n1"}, tokens.asked)
	assert.Equal(t, p.Name, now.Name)
	assert.Equal(t, tokens.caller.Expires, now.Expires)
	assert.Equal(t, tokens.caller, now.Credential.(credential).caller, "the policy is asked with what the token says now")

	_, err = a.Renew(t.Context(), now, session.Renewal{Token: "bad"})
	assert.Error(t, err)
}

func TestSessionAuthority_ACertificateIsVerifiedAgainByWhatIsTrustedNow(t *testing.T) {
	verifier := &recordingTokens{trusts: true, caller: Caller{Name: "alice", Groups: []string{"new"}, Source: "x509", Expires: time.Now().Add(time.Hour)}}
	a := newAuthority(&recordingAuthz{}, verifier, cleanPods())
	p := principalOf(upgrade(""), Caller{Name: "alice", Source: "x509"})
	now, err := a.Renew(t.Context(), p, session.Renewal{})
	require.NoError(t, err)
	assert.Equal(t, upgrade("").TLS.PeerCertificates, verifier.chain)
	assert.Equal(t, p.Name, now.Name)
	assert.Equal(t, verifier.caller, now.Credential.(credential).caller)
	_, err = a.Renew(t.Context(), now, session.Renewal{Token: "t"})
	assert.Error(t, err, "a token in place of the certificate")
	verifier.trusts = false
	_, err = a.Renew(t.Context(), now, session.Renewal{})
	assert.Error(t, err)
}
