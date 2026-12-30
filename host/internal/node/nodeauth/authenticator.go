package nodeauth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi/dpop"
)

// Authenticator turns a request's one credential, a bearer token or a client
// certificate, into its caller (ADR 0125 items 2 to 4). A token bound to a key
// needs a proof made for the request with that key (ADR 0252).
type Authenticator struct {
	issuers []tokenIssuer
	cas     []*caSource
	spiffe  *spiffeBundles
	proofs  *dpop.Verifier
	served  func(host string) bool
	now     func() time.Time
}

var (
	_ node.Authenticator      = (*Authenticator)(nil)
	_ node.CredentialVerifier = (*Authenticator)(nil)
)

// NewAuthenticator answers the authenticator cfg describes. api is the
// cluster's API server, needed only for its ServiceAccount issuer; log takes
// what a SPIFFE Workload API stream reports. proofs outlives the
// authenticator, so that a proof used at one configuration is used at the next.
// served answers whether the node agent is served as a host, which a proof has
// to name.
func NewAuthenticator(ctx context.Context, cfg Authentication, api *APIServer, proofs *dpop.Verifier, served func(host string) bool, log *slog.Logger) (*Authenticator, error) {
	a := &Authenticator{now: time.Now, proofs: proofs, served: served}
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
		return fail("a client certificate and a token together", nil)
	case certGiven:
		caller, err := a.VerifyCertificate(r.TLS.PeerCertificates)
		if err != nil {
			return fail("the client certificate", err)
		}
		return caller, nil
	case tokenGiven:
		caller, err := a.fromToken(r, authorization)
		if err != nil {
			return fail("the token", err)
		}
		return caller, nil
	}
	return fail("no credential", nil)
}

func (a *Authenticator) fromToken(r *http.Request, authorization []string) (node.Caller, error) {
	if len(authorization) != 1 {
		return node.Caller{}, errors.New("more than one Authorization header")
	}
	scheme, raw, _ := strings.Cut(authorization[0], " ")
	proves := strings.EqualFold(scheme, "DPoP")
	if raw == "" || (!proves && !strings.EqualFold(scheme, "Bearer")) {
		return node.Caller{}, errors.New("the Authorization header has no token of the scheme Bearer or DPoP")
	}
	proofs := r.Header.Values("DPoP")
	if len(proofs) > 1 {
		return node.Caller{}, errors.New("more than one DPoP header")
	}
	request := dpop.RequestOf(r)
	request.Token = strings.TrimSpace(raw)
	caller, bound, err := a.verifyToken(r.Context(), strings.Join(proofs, ""), request)
	switch {
	case err != nil:
		return node.Caller{}, err
	case bound && !proves:
		return node.Caller{}, errors.New("a token bound to a key comes by the scheme DPoP")
	case !bound && proves:
		return node.Caller{}, errors.New("a token by the scheme DPoP is bound to no key")
	}
	return caller, nil
}

// VerifyToken implements node.CredentialVerifier.
func (a *Authenticator) VerifyToken(ctx context.Context, proof string, r dpop.Request) (node.Caller, error) {
	caller, _, err := a.verifyToken(ctx, proof, r)
	return caller, err
}

// verifyToken is VerifyToken, and answers whether the token is bound to a key.
func (a *Authenticator) verifyToken(ctx context.Context, proof string, r dpop.Request) (_ node.Caller, bound bool, _ error) {
	tok, err := parseToken(r.Token)
	if err != nil {
		return node.Caller{}, false, err
	}
	var said jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&said); err != nil {
		return node.Caller{}, false, err
	}
	issuer, err := a.issuerOf(ctx, said.Issuer)
	if err != nil {
		return node.Caller{}, false, err
	}
	caller, err := issuer.authenticate(ctx, tok, a.now())
	if err != nil {
		return node.Caller{}, false, err
	}
	// The claims are verified from here on.
	thumbprint, err := boundKey(tok)
	if err != nil {
		return node.Caller{}, false, err
	}
	if thumbprint != "" {
		if at, err := url.Parse(r.URL); err != nil || !a.served(at.Hostname()) {
			return node.Caller{}, false, errors.New("the token is bound to a key: the call names a host the node agent is not served as")
		}
		if err := a.proofs.Verify(proof, thumbprint, r); err != nil {
			return node.Caller{}, false, fmt.Errorf("the token is bound to a key: %w", err)
		}
	}
	caller.Expires = said.Expiry.Time().Add(jwtLeeway)
	return caller, thumbprint != "", nil
}

// issuerOf answers the configured issuer of this name.
func (a *Authenticator) issuerOf(ctx context.Context, name string) (tokenIssuer, error) {
	for _, issuer := range a.issuers {
		if known := issuer.name(ctx); known != "" && known == name {
			return issuer, nil
		}
	}
	// An issuer whose name is not known cannot be told from a stranger, so its
	// cause is said here rather than left for the log alone.
	for _, issuer := range a.issuers {
		if sa, ok := issuer.(*serviceAccountIssuer); ok {
			if cause := sa.unknownCause(); cause != "" {
				return nil, fmt.Errorf("no configured issuer is %q; the cluster's ServiceAccount issuer is not known: %s", name, cause)
			}
		}
	}
	return nil, fmt.Errorf("no configured issuer is %q", name)
}

// VerifyCertificate implements node.CredentialVerifier.
func (a *Authenticator) VerifyCertificate(chain []*x509.Certificate) (node.Caller, error) {
	now := a.now()
	if isSPIFFE(chain[0]) {
		if a.spiffe.empty() {
			return node.Caller{}, errors.New("a SPIFFE certificate, and no trust domain is configured")
		}
		caller, err := a.spiffe.authenticate(chain, now)
		caller.Expires = chain[0].NotAfter
		return caller, err
	}
	for _, src := range a.cas {
		caller, ok, err := src.authenticate(chain, now)
		if ok || err != nil {
			caller.Expires = chain[0].NotAfter
			return caller, err
		}
	}
	return node.Caller{}, errors.New("it chains to no configured CA for client authentication")
}
