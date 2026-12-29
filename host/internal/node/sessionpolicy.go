package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/nodeapi"
)

// TokenVerifier verifies the token a renewal of a session brings.
type TokenVerifier interface {
	// VerifyToken answers who r.Token speaks for. proof is the DPoP proof for r, which a token bound to
	// a key needs.
	VerifyToken(ctx context.Context, proof string, r dpop.Request) (Caller, error)
}

// credential is what the policy is asked with for a session's principal.
type credential struct {
	caller Caller
	// upgrade is what a renewal's proof is for, but for its token and its nonce. It is the request the
	// session was opened by.
	upgrade dpop.Request
	// byToken says that a token was given, which a renewal needs again.
	byToken bool
	remote  string
}

// principalOf answers who r, whose credential verified as caller's, speaks for in a session.
func principalOf(r *http.Request, caller Caller) session.Principal {
	return (credential{
		caller: caller, upgrade: dpop.RequestOf(r), byToken: len(r.Header.Values("Authorization")) > 0, remote: r.RemoteAddr,
	}).principal()
}

// principal names the caller with where its name is from, since two issuers may give the same one.
func (c credential) principal() session.Principal {
	p := session.Principal{
		Name:    fmt.Sprintf("%q %q %q", c.caller.Source, c.caller.Issuer, c.caller.Name),
		Expires: c.caller.Expires, Credential: c,
	}
	if !c.caller.Actor.IsZero() {
		p.Actor = fmt.Sprintf("%q %q", c.caller.Actor.Issuer, c.caller.Actor.Subject)
	}
	return p
}

// sessionAuthority asks the node API's policy for the sessions of one computer. For the right to run
// commands it checks the Pod's spec too, as the node API's calls into the guest do.
type sessionAuthority struct {
	tokens   TokenVerifier
	authz    Authorizer
	pods     *podPolicy
	resource Resource
	log      *slog.Logger
}

var roleNames = map[computerv1alpha1.Role]string{
	computerv1alpha1.Role_ROLE_PERSON: computerapi.RolePerson,
	computerv1alpha1.Role_ROLE_AGENT:  computerapi.RoleAgent,
}

// Decide implements session.Authority. Each right that is taken is logged with who took it, as each
// call of the node API is, and each refusal; that a right still holds at a renewal is not.
func (a *sessionAuthority) Decide(ctx context.Context, p session.Principal, ask session.Ask) session.Decision {
	c, ok := p.Credential.(credential)
	if !ok {
		return session.Refuse
	}
	access := Access{
		Caller: c.caller, Action: nodeapi.Action(ask.Action), Resource: a.resource, RequestID: newID(), RemoteAddress: c.remote, Fresh: ask.Fresh,
	}
	if ask.Action == computerapi.ActionRoleAssume {
		if access.Resource.Role = roleNames[ask.Role]; access.Resource.Role == "" {
			return session.Refuse
		}
	}
	log := a.log.With("request_id", access.RequestID, "caller", c.caller.Name, "actor_issuer", c.caller.Actor.Issuer, "actor", c.caller.Actor.Subject,
		"action", access.Action, "role", access.Resource.Role)
	allowed, err := a.authz.Authorize(ctx, access)
	switch {
	case err != nil:
		log.Warn("a session's authorization failed", "error", err)
		return session.Unavailable
	case !allowed:
		log.Info("a session was refused a right")
		return session.Refuse
	}
	if ask.Action == computerapi.ActionProcess {
		if d := a.mayRunCommands(ctx); d != session.Allow {
			return d
		}
	}
	if !ask.Fresh {
		log.Info("a session was allowed a right")
	}
	return session.Allow
}

func (a *sessionAuthority) mayRunCommands(ctx context.Context) session.Decision {
	switch name, detail := a.pods.check(ctx, a.resource.Sandbox, a.resource.PodUID); name {
	case "":
		return session.Allow
	case nodeapi.ProblemPodPolicyUnavailable:
		a.log.Warn("the Pod of a computer cannot be checked", "detail", detail)
		return session.Unavailable
	default:
		a.log.Info("a session may run no command", "detail", detail)
		return session.Refuse
	}
}

// Renew implements session.Authority. A certificate is the connection's and is not given again, so
// what it gave holds until it expires.
func (a *sessionAuthority) Renew(ctx context.Context, p session.Principal, r session.Renewal) (session.Principal, error) {
	c, ok := p.Credential.(credential)
	switch {
	case !ok:
		return session.Principal{}, errors.New("the session has no credential")
	case !c.byToken && r.Token != "":
		return session.Principal{}, errors.New("the session was opened with no token")
	case !c.byToken && !c.caller.Expires.IsZero() && !time.Now().Before(c.caller.Expires):
		return session.Principal{}, errors.New("the certificate has expired")
	case !c.byToken:
		return p, nil
	}
	request := c.upgrade
	request.Token, request.Nonce = r.Token, r.Nonce
	caller, err := a.tokens.VerifyToken(ctx, r.Proof, request)
	if err != nil {
		a.log.Info("the credential of a session's renewal does not verify", "caller", c.caller.Name, "error", err)
		return session.Principal{}, err
	}
	c.caller = caller
	return c.principal(), nil
}
