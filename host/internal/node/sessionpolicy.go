package node

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/garamsh/mica/host/internal/node/session"
	"github.com/garamsh/mica/lib/computerapi"
	computerv1alpha1 "github.com/garamsh/mica/lib/computerapi/computer/v1alpha1"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/nodeapi"
)

// CredentialVerifier verifies the credential a session is renewed with.
type CredentialVerifier interface {
	// VerifyCertificate answers who the client certificate that chain begins with speaks for.
	VerifyCertificate(chain []*x509.Certificate) (Caller, error)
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
	// certificate is the client's, with the chain it sent, where it gave no token. A renewal with a token
	// brings another.
	certificate []*x509.Certificate
	remote      string
}

// principalOf answers who r, whose credential verified as caller's, speaks for in a session.
func principalOf(r *http.Request, caller Caller) session.Principal {
	c := credential{caller: caller, upgrade: dpop.RequestOf(r), remote: r.RemoteAddr}
	if r.TLS != nil {
		c.certificate = r.TLS.PeerCertificates
	}
	return c.principal()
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

// sessionAuthority asks the node API's policy for the sessions of one computer. For the rights on
// processes and devices it checks the Pod's spec too, as the node API's calls into the guest do.
type sessionAuthority struct {
	credentials CredentialVerifier
	authz       Authorizer
	pods        *podPolicy
	resource    Resource
	log         *slog.Logger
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
	if ask.Device != "" {
		access.ActionProperties = map[string]string{computerapi.PropertyDevice: ask.Device}
	}
	log := a.log.With("request_id", access.RequestID, "caller", c.caller.Name, "actor_issuer", c.caller.Actor.Issuer, "actor", c.caller.Actor.Subject,
		"action", access.Action, "role", access.Resource.Role, "device", ask.Device)
	allowed, err := a.authz.Authorize(ctx, access)
	switch {
	case err != nil:
		log.Warn("a session's authorization failed", "error", err)
		return session.Unavailable
	case !allowed:
		log.Info("a session was refused a right")
		return session.Refuse
	}
	switch ask.Action {
	case computerapi.ActionProcess, computerapi.ActionDeviceWatch, computerapi.ActionDeviceControl:
		if d := a.mayEnter(ctx); d != session.Allow {
			return d
		}
	}
	if !ask.Fresh {
		log.Info("a session was allowed a right")
	}
	return session.Allow
}

// mayEnter answers whether calls may enter the Pod's guest. A device is held to what a command is: who
// has the keyboard can run one.
func (a *sessionAuthority) mayEnter(ctx context.Context) session.Decision {
	switch name, detail := a.pods.check(ctx, a.resource.Sandbox, a.resource.PodUID); name {
	case "":
		return session.Allow
	case nodeapi.ProblemPodPolicyUnavailable:
		a.log.Warn("the Pod of a computer cannot be checked", "detail", detail)
		return session.Unavailable
	default:
		a.log.Info("a session may not enter the guest", "detail", detail)
		return session.Refuse
	}
}

// Renew implements session.Authority. A certificate is the connection's and is not given again, so the
// one it was opened with is verified again, by what is trusted now. A socket is the connection's too, and
// whether it still opens the computer is the policy's to answer, which the session asks next.
func (a *sessionAuthority) Renew(ctx context.Context, p session.Principal, r session.Renewal) (session.Principal, error) {
	c, ok := p.Credential.(credential)
	if !ok {
		return session.Principal{}, errors.New("the session has no credential")
	}
	var caller Caller
	var err error
	switch {
	case c.caller.Source == SourceSocket && r.Token == "":
		caller = c.caller
	case len(c.certificate) == 0 && c.caller.Source != SourceSocket:
		request := c.upgrade
		request.Token, request.Nonce = r.Token, r.Nonce
		caller, err = a.credentials.VerifyToken(ctx, r.Proof, request)
	case r.Token != "":
		err = errors.New("the session was opened with no token")
	default:
		caller, err = a.credentials.VerifyCertificate(c.certificate)
	}
	if err != nil {
		a.log.Info("the credential of a session's renewal does not verify", "caller", c.caller.Name, "error", err)
		return session.Principal{}, err
	}
	c.caller = caller
	return c.principal(), nil
}
