package nodeauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/garamsh/mvmd/host/internal/node"
)

// Authenticator turns a request's one credential, a bearer token or a client
// certificate, into its caller (ADR 0125 items 2 to 4).
type Authenticator struct {
	issuers []tokenIssuer
	cas     []*caSource
	spiffe  *spiffeBundles
	now     func() time.Time
}

var _ node.Authenticator = (*Authenticator)(nil)

// NewAuthenticator answers the authenticator cfg describes. api is the
// cluster's API server, needed only for its ServiceAccount issuer; log takes
// what a SPIFFE Workload API stream reports.
func NewAuthenticator(ctx context.Context, cfg Authentication, api *APIServer, log *slog.Logger) (*Authenticator, error) {
	a := &Authenticator{now: time.Now}
	for _, j := range cfg.JWT {
		issuer, err := newOIDCIssuer(j)
		if err != nil {
			return nil, err
		}
		a.issuers = append(a.issuers, issuer)
	}
	// The cluster's issuer comes last: its name is known only once its
	// discovery document is read from the API server.
	if cfg.ServiceAccount.On() {
		if api == nil {
			return nil, errors.New("the cluster's ServiceAccount issuer needs the API server")
		}
		a.issuers = append(a.issuers, newServiceAccountIssuer(cfg.ServiceAccount, api, log))
	}
	for _, x := range cfg.X509 {
		src, err := newCASource(x)
		if err != nil {
			return nil, err
		}
		a.cas = append(a.cas, src)
	}
	spiffe, err := newSPIFFEBundles(ctx, cfg.SPIFFE, log)
	if err != nil {
		return nil, err
	}
	a.spiffe = spiffe
	return a, nil
}

// Close ends the Workload API connections the SPIFFE sources hold.
func (a *Authenticator) Close() error { return a.spiffe.Close() }

// Authenticate answers the caller of r, or an *node.AuthenticationError.
func (a *Authenticator) Authenticate(r *http.Request) (node.Caller, error) {
	authorization := r.Header.Values("Authorization")
	tokenGiven := len(authorization) > 0
	certGiven := r.TLS != nil && len(r.TLS.PeerCertificates) > 0
	fail := func(reason string, err error) (node.Caller, error) {
		if err != nil {
			reason += ": " + err.Error()
		}
		return node.Caller{}, &node.AuthenticationError{TokenGiven: tokenGiven, Reason: reason}
	}
	switch {
	case tokenGiven && certGiven:
		return fail("a client certificate and a bearer token together", nil)
	case certGiven:
		caller, err := a.fromCertificate(r)
		if err != nil {
			return fail("the client certificate", err)
		}
		return caller, nil
	case tokenGiven:
		caller, err := a.fromToken(r.Context(), authorization)
		if err != nil {
			return fail("the bearer token", err)
		}
		return caller, nil
	}
	return fail("no credential", nil)
}

func (a *Authenticator) fromToken(ctx context.Context, authorization []string) (node.Caller, error) {
	if len(authorization) != 1 {
		return node.Caller{}, errors.New("more than one Authorization header")
	}
	scheme, raw, ok := strings.Cut(authorization[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || raw == "" {
		return node.Caller{}, errors.New("the Authorization header is not a bearer token")
	}
	tok, err := parseToken(strings.TrimSpace(raw))
	if err != nil {
		return node.Caller{}, err
	}
	var unverified jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&unverified); err != nil {
		return node.Caller{}, err
	}
	for _, issuer := range a.issuers {
		if name := issuer.name(ctx); name != "" && name == unverified.Issuer {
			return issuer.authenticate(ctx, tok, a.now())
		}
	}
	// An issuer whose name is not known cannot be told from a stranger, so its
	// cause is said here rather than left for the log alone.
	for _, issuer := range a.issuers {
		if sa, ok := issuer.(*serviceAccountIssuer); ok {
			if cause := sa.unknownCause(); cause != "" {
				return node.Caller{}, fmt.Errorf("no configured issuer is %q; the cluster's ServiceAccount issuer is not known: %s", unverified.Issuer, cause)
			}
		}
	}
	return node.Caller{}, fmt.Errorf("no configured issuer is %q", unverified.Issuer)
}

func (a *Authenticator) fromCertificate(r *http.Request) (node.Caller, error) {
	chain := r.TLS.PeerCertificates
	now := a.now()
	if isSPIFFE(chain[0]) {
		if a.spiffe.empty() {
			return node.Caller{}, errors.New("a SPIFFE certificate, and no trust domain is configured")
		}
		return a.spiffe.authenticate(chain, now)
	}
	for _, src := range a.cas {
		caller, ok, err := src.authenticate(chain, now)
		if ok || err != nil {
			return caller, err
		}
	}
	return node.Caller{}, errors.New("it chains to no configured CA for client authentication")
}
