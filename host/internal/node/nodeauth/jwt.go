package nodeauth

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"

	"github.com/garamsh/mica/host/internal/node"
)

// jwksAccept is the Accept of a key set's fetch: the API server's JWKS
// endpoint serves application/jwk-set+json alone and answers 406 to a request
// that accepts application/json only.
const jwksAccept = "application/jwk-set+json, application/json"

// Rules of ADR 0125 item 3.
const (
	jwtLeeway          = 60 * time.Second
	unknownKeyRefetch  = 5 * time.Minute
	keysRefetchAtLeast = time.Hour
	// firstFetchRetry spaces the tries to fetch keys never fetched yet.
	firstFetchRetry = 10 * time.Second
	// keyFetchTimeout bounds a fetch of an issuer's keys, which no one call's
	// context does.
	keyFetchTimeout     = 30 * time.Second
	serviceAccountGroup = "system:serviceaccounts"
	// serviceAccountUserPrefix starts every ServiceAccount's user name.
	serviceAccountUserPrefix = "system:serviceaccount:"
	// systemPrefix is Kubernetes' own names, which no other issuer may map to.
	systemPrefix = "system:"
	// maxActorLength bounds the bytes of an act claim's sub and iss, which the
	// log and the decision cache hold; a longer one refuses the token.
	maxActorLength = 1024
)

// signingAlgorithms are the asymmetric algorithms a token may be signed by;
// none and HMAC are refused.
var signingAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
	jose.EdDSA,
}

// parseToken parses a compact JWS whose algorithm is one of
// signingAlgorithms, without verifying it.
func parseToken(raw string) (*jwt.JSONWebToken, error) {
	return jwt.ParseSigned(raw, signingAlgorithms)
}

// unverifiedSubject answers a token's sub without verifying the token.
func unverifiedSubject(raw string) (string, error) {
	tok, err := parseToken(raw)
	if err != nil {
		return "", err
	}
	var c jwt.Claims
	if err := tok.UnsafeClaimsWithoutVerification(&c); err != nil {
		return "", err
	}
	return c.Subject, nil
}

// keyFetcher answers an issuer's identifier and its current keys.
type keyFetcher func(ctx context.Context) (issuer string, keys jose.JSONWebKeySet, err error)

// keySet is an issuer's keys, refetched when a token names a key it does not
// hold, at most every 5 minutes, and at least hourly. Its lock is not held
// while the keys are fetched: a call that holds keys to verify by is not kept
// waiting for another's fetch to end, and calls that need a fetch share one.
type keySet struct {
	fetch keyFetcher
	now   func() time.Time

	mu       sync.Mutex
	issuer   string
	keys     jose.JSONWebKeySet
	fetched  time.Time
	tried    time.Time
	inflight *keyFetch
}

// keyFetch is a fetch under way, which the calls that need keys wait on.
type keyFetch struct {
	done chan struct{}
	err  error
}

// held answers whether keys have ever been fetched.
func (k *keySet) held() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return !k.fetched.IsZero()
}

func newKeySet(fetch keyFetcher) *keySet { return &keySet{fetch: fetch, now: time.Now} }

// refresh fetches the keys, or waits for the fetch under way; a failure keeps
// the keys held. The fetch runs apart from the call that starts it, under
// keyFetchTimeout, so a call that gives up ends only its own wait and the
// calls waiting on the same fetch still get its keys. Called without mu.
func (k *keySet) refresh(ctx context.Context) error {
	k.mu.Lock()
	f := k.inflight
	if f == nil {
		f = &keyFetch{done: make(chan struct{})}
		k.inflight = f
		k.tried = k.now()
		go k.run(context.WithoutCancel(ctx), f, k.tried)
	}
	k.mu.Unlock()
	select {
	case <-f.done:
		return f.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// run carries out the fetch f, tried at tried, and ends it.
func (k *keySet) run(ctx context.Context, f *keyFetch, tried time.Time) {
	ctx, cancel := context.WithTimeout(ctx, keyFetchTimeout)
	defer cancel()
	issuer, keys, err := k.fetch(ctx)
	k.mu.Lock()
	if err == nil {
		k.issuer, k.keys, k.fetched = issuer, keys, tried
	}
	f.err = err
	k.inflight = nil
	k.mu.Unlock()
	close(f.done)
}

// current answers the issuer and the keys, refetching them when they are an
// hour old.
func (k *keySet) current(ctx context.Context) (string, jose.JSONWebKeySet, error) {
	if err := k.freshen(ctx); err != nil {
		return "", jose.JSONWebKeySet{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.issuer, k.keys, nil
}

// freshen fetches the keys if none are held or they are an hour old. A
// failed refetch keeps the old keys; a call that finds keys held while a
// fetch is under way uses them. Called without mu.
func (k *keySet) freshen(ctx context.Context) error {
	k.mu.Lock()
	held, now := !k.fetched.IsZero(), k.now()
	switch {
	case k.inflight != nil && held:
		k.mu.Unlock()
		return nil
	case k.inflight != nil:
	case !held && !k.tried.IsZero() && now.Sub(k.tried) < firstFetchRetry:
		k.mu.Unlock()
		return errors.New("the issuer's keys could not be fetched yet")
	case held && now.Sub(k.fetched) < keysRefetchAtLeast, held && now.Sub(k.tried) < unknownKeyRefetch:
		k.mu.Unlock()
		return nil
	}
	k.mu.Unlock()
	err := k.refresh(ctx)
	k.mu.Lock()
	held = !k.fetched.IsZero()
	k.mu.Unlock()
	if err != nil && !held {
		return fmt.Errorf("fetch the issuer's keys: %w", err)
	}
	return nil
}

// keysFor answers the keys a token's kid names, every key when it names
// none; an unknown kid refetches the keys if the last try is 5 minutes old,
// or waits for the fetch under way.
func (k *keySet) keysFor(ctx context.Context, kid string) ([]jose.JSONWebKey, error) {
	if err := k.freshen(ctx); err != nil {
		return nil, err
	}
	k.mu.Lock()
	match := k.match(kid)
	again := len(match) == 0 && (k.inflight != nil || k.now().Sub(k.tried) >= unknownKeyRefetch)
	k.mu.Unlock()
	if again {
		_ = k.refresh(ctx)
		k.mu.Lock()
		match = k.match(kid)
		k.mu.Unlock()
	}
	if len(match) == 0 {
		return nil, fmt.Errorf("the issuer has no key %q", kid)
	}
	return match, nil
}

// match answers the keys kid names. Called with mu.
func (k *keySet) match(kid string) []jose.JSONWebKey {
	if kid == "" {
		return k.keys.Keys
	}
	return k.keys.Key(kid)
}

// claims is what a verified token says: its registered claims and all of
// them by name.
type claims struct {
	std   jwt.Claims
	all   map[string]any
	actor node.Actor
}

// verifyToken checks tok's signature by keys and its registered claims: iss,
// an accepted aud, exp and nbf with leeway, and exp - iat within maxLifetime.
func verifyToken(ctx context.Context, tok *jwt.JSONWebToken, keys *keySet, issuer string, audiences []string, maxLifetime time.Duration, now time.Time) (claims, error) {
	if len(tok.Headers) != 1 {
		return claims{}, errors.New("the token has not exactly one signature")
	}
	candidates, err := keys.keysFor(ctx, tok.Headers[0].KeyID)
	if err != nil {
		return claims{}, err
	}
	var c claims
	verified := false
	for _, key := range candidates {
		if !key.Valid() || !key.IsPublic() {
			continue
		}
		if err := tok.Claims(key.Key, &c.std, &c.all); err == nil {
			verified = true
			break
		}
	}
	if !verified {
		return claims{}, errors.New("the signature does not verify by the issuer's keys")
	}
	if err := c.std.ValidateWithLeeway(jwt.Expected{Issuer: issuer, AnyAudience: audiences, Time: now}, jwtLeeway); err != nil {
		return claims{}, err
	}
	if c.std.Expiry == nil || c.std.IssuedAt == nil {
		return claims{}, errors.New("the token has no exp or no iat")
	}
	if lifetime := c.std.Expiry.Time().Sub(c.std.IssuedAt.Time()); lifetime > maxLifetime {
		return claims{}, fmt.Errorf("the token lasts %s, longer than the issuer's %s", lifetime, maxLifetime)
	}
	if c.actor, err = actorOf(c.all); err != nil {
		return claims{}, err
	}
	return c, nil
}

// actorOf answers the actor of a token's claims: the iss and sub of its
// outermost act claim (RFC 8693 section 4.1), whose own nested act, the
// earlier actors, decides nothing and is ignored. A token without act has
// none; an act that is not an object with a non-empty string sub, and an iss
// that is present but not a non-empty string, refuses the token.
func actorOf(all map[string]any) (node.Actor, error) {
	raw, ok := all["act"]
	if !ok {
		return node.Actor{}, nil
	}
	act, ok := raw.(map[string]any)
	if !ok {
		return node.Actor{}, errors.New(`the claim "act" is not an object`)
	}
	sub, ok := act["sub"].(string)
	if !ok || sub == "" || len(sub) > maxActorLength {
		return node.Actor{}, fmt.Errorf(`the claim "act" has no non-empty string "sub" of at most %d bytes`, maxActorLength)
	}
	a := node.Actor{Subject: sub}
	if raw, present := act["iss"]; present {
		if a.Issuer, ok = raw.(string); !ok || a.Issuer == "" || len(a.Issuer) > maxActorLength {
			return node.Actor{}, fmt.Errorf(`the claim "act" has an "iss" that is not a non-empty string of at most %d bytes`, maxActorLength)
		}
	}
	return a, nil
}

// boundKey answers the thumbprint of the key a token is bound to by its claim
// cnf.jkt (RFC 9449 section 6), "" for a token without cnf. A cnf that is
// anything else binds the token in a way that is not checked here, so it
// refuses the token.
func boundKey(tok *jwt.JSONWebToken) (string, error) {
	var all map[string]any
	if err := tok.UnsafeClaimsWithoutVerification(&all); err != nil {
		return "", err
	}
	raw, ok := all["cnf"]
	if !ok {
		return "", nil
	}
	cnf, _ := raw.(map[string]any)
	thumbprint, _ := cnf["jkt"].(string)
	if thumbprint == "" || len(cnf) != 1 {
		return "", errors.New(`the claim "cnf" is not the "jkt" of one key`)
	}
	return thumbprint, nil
}

// tokenIssuer is one issuer whose tokens are accepted.
type tokenIssuer interface {
	// name answers the iss its tokens carry, or "" while it is not known.
	name(ctx context.Context) string
	// authenticate verifies a token whose iss is name and answers its caller.
	authenticate(ctx context.Context, tok *jwt.JSONWebToken, now time.Time) (node.Caller, error)
}

// oidcIssuer is an entry of nodeAPI.authentication.jwt.
type oidcIssuer struct {
	cfg  JWTIssuer
	keys *keySet
}

// discoveryDocument is the part of an OpenID Provider's metadata read here.
type discoveryDocument struct {
	Issuer  string `json:"issuer"`
	JWKSURI string `json:"jwks_uri"`
}

func newOIDCIssuer(cfg JWTIssuer) (*oidcIssuer, error) {
	client := &http.Client{Timeout: 10 * time.Second}
	if cfg.Issuer.CertificateAuthority != "" {
		ca, err := os.ReadFile(cfg.Issuer.CertificateAuthority)
		if err != nil {
			return nil, fmt.Errorf("issuer %s: %w", cfg.Issuer.URL, err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(ca) {
			return nil, fmt.Errorf("issuer %s: the CA file holds no PEM certificate", cfg.Issuer.URL)
		}
		client.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}
	}
	discovery := cfg.Issuer.DiscoveryURL
	if discovery == "" {
		discovery = strings.TrimSuffix(cfg.Issuer.URL, "/") + "/.well-known/openid-configuration"
	}
	fetch := func(ctx context.Context) (string, jose.JSONWebKeySet, error) {
		var doc discoveryDocument
		if err := getJSON(ctx, client, discovery, "application/json", &doc); err != nil {
			return "", jose.JSONWebKeySet{}, err
		}
		if doc.Issuer != cfg.Issuer.URL {
			return "", jose.JSONWebKeySet{}, fmt.Errorf("the discovery document names issuer %q, not %q", doc.Issuer, cfg.Issuer.URL)
		}
		if err := httpsURL(doc.JWKSURI); err != nil {
			return "", jose.JSONWebKeySet{}, fmt.Errorf("jwks_uri: %w", err)
		}
		var keys jose.JSONWebKeySet
		if err := getJSON(ctx, client, doc.JWKSURI, jwksAccept, &keys); err != nil {
			return "", jose.JSONWebKeySet{}, err
		}
		return doc.Issuer, keys, nil
	}
	return &oidcIssuer{cfg: cfg, keys: newKeySet(fetch)}, nil
}

func getJSON(ctx context.Context, client *http.Client, url, accept string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", accept)
	return doJSON(client, req, out)
}

func (o *oidcIssuer) name(context.Context) string { return o.cfg.Issuer.URL }

func (o *oidcIssuer) authenticate(ctx context.Context, tok *jwt.JSONWebToken, now time.Time) (node.Caller, error) {
	c, err := verifyToken(ctx, tok, o.keys, o.cfg.Issuer.URL, o.cfg.Issuer.Audiences, o.cfg.MaxTokenLifetime, now)
	if err != nil {
		return node.Caller{}, err
	}
	m := o.cfg.ClaimMappings
	user, ok := c.all[m.Username.Claim].(string)
	if !ok || user == "" {
		return node.Caller{}, fmt.Errorf("the claim %q is not a non-empty string", m.Username.Claim)
	}
	caller := node.Caller{Name: *m.Username.Prefix + user, Source: sourceOIDC, Issuer: o.cfg.Issuer.URL, Actor: c.actor}
	if m.Groups != nil {
		groups, err := stringsClaim(c.all, m.Groups.Claim)
		if err != nil {
			return node.Caller{}, err
		}
		for _, g := range groups {
			caller.Groups = append(caller.Groups, *m.Groups.Prefix+g)
		}
	}
	for _, e := range m.Extra {
		values, err := stringsClaim(c.all, e.Claim)
		if err != nil {
			return node.Caller{}, err
		}
		if len(values) > 0 {
			if caller.Attributes == nil {
				caller.Attributes = map[string][]string{}
			}
			caller.Attributes[e.Key] = values
		}
	}
	return caller, refuseSystem(caller)
}

// stringsClaim answers a claim that is a string or a list of strings; an
// absent claim is no values.
func stringsClaim(all map[string]any, claim string) ([]string, error) {
	switch v := all[claim].(type) {
	case nil:
		return nil, nil
	case string:
		return []string{v}, nil
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("the claim %q holds a value that is not a string", claim)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("the claim %q is neither a string nor a list of strings", claim)
	}
}

// refuseSystem refuses a caller of any source but the cluster's own issuer
// whose name or a group begins system:, so that no other source speaks as a
// Kubernetes identity.
func refuseSystem(c node.Caller) error {
	if strings.HasPrefix(c.Name, systemPrefix) {
		return fmt.Errorf("the name %q maps into Kubernetes' system: names", c.Name)
	}
	for _, g := range c.Groups {
		if strings.HasPrefix(g, systemPrefix) {
			return fmt.Errorf("the group %q maps into Kubernetes' system: names", g)
		}
	}
	return nil
}

// serviceAccountIssuer is the cluster's own ServiceAccount issuer, its
// discovery document and keys read from the API server. A token is checked by
// those keys alone and not sent for TokenReview, so it is accepted until it
// ends even after its Pod is gone (ADR 0125 item 3).
type serviceAccountIssuer struct {
	cfg  ServiceAccountIssuer
	keys *keySet
	log  *slog.Logger

	// failure is the last failed fetch, zero once one succeeds; a change of
	// its kind is logged.
	failMu  sync.Mutex
	failure fetchFailure
}

// fetchFailure is a failed fetch: kind is stable across tries of the same
// failure, text is the error as last seen.
type fetchFailure struct{ kind, text string }

// failureKind answers what stays the same when a fetch fails the same way
// again: the HTTP status of an answer refused, else the type of the error at
// the bottom of the chain, so that a changing address, port or duration in its
// text does not read as a new cause.
func failureKind(err error) string {
	if status, ok := errors.AsType[*statusError](err); ok {
		return fmt.Sprintf("status %d", status.code)
	}
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return fmt.Sprintf("%T", err)
		}
		err = next
	}
}

// serviceAccountClaims is the kubernetes.io claim of a ServiceAccount token.
type serviceAccountClaims struct {
	Namespace      string     `json:"namespace"`
	ServiceAccount *objectRef `json:"serviceaccount"`
	Pod            *objectRef `json:"pod"`
	Node           *objectRef `json:"node"`
}

type objectRef struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
}

func newServiceAccountIssuer(cfg ServiceAccountIssuer, api *APIServer, log *slog.Logger) *serviceAccountIssuer {
	s := &serviceAccountIssuer{cfg: cfg, log: log}
	read := func(ctx context.Context) (string, jose.JSONWebKeySet, error) {
		var doc discoveryDocument
		if err := api.do(ctx, http.MethodGet, "/.well-known/openid-configuration", nil, &doc); err != nil {
			return "", jose.JSONWebKeySet{}, err
		}
		if doc.Issuer == "" {
			return "", jose.JSONWebKeySet{}, errors.New("the API server's discovery document names no issuer")
		}
		var keys jose.JSONWebKeySet
		if err := api.doAccepting(ctx, http.MethodGet, "/openid/v1/jwks", jwksAccept, nil, &keys); err != nil {
			return "", jose.JSONWebKeySet{}, err
		}
		return doc.Issuer, keys, nil
	}
	// The cause of a failed fetch is kept and logged once per change, since
	// the caller only learns that the issuer is not known.
	s.keys = newKeySet(func(ctx context.Context) (string, jose.JSONWebKeySet, error) {
		issuer, keys, err := read(ctx)
		s.noteFetch(err)
		return issuer, keys, err
	})
	return s
}

// noteFetch records the outcome of a fetch of the issuer's discovery document
// and keys, and logs a failure whose kind differs from the last one. The cause
// is the error of the API server's answer, never the token.
func (s *serviceAccountIssuer) noteFetch(err error) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if err == nil {
		if s.failure != (fetchFailure{}) {
			s.log.Info("the cluster's ServiceAccount issuer is read from the API server again")
		}
		s.failure = fetchFailure{}
		return
	}
	last := s.failure
	s.failure = fetchFailure{kind: failureKind(err), text: err.Error()}
	if s.failure.kind == last.kind {
		return
	}
	if s.keys.held() {
		s.log.Warn("the cluster's ServiceAccount issuer's keys cannot be read again from the API server: the keys held are used until it can", "error", err)
		return
	}
	s.log.Warn("the cluster's ServiceAccount issuer cannot be read from the API server: every ServiceAccount token is refused until it can", "error", err)
}

// unknownCause answers why the issuer is not known, "" when it is known or
// no fetch has failed.
func (s *serviceAccountIssuer) unknownCause() string {
	if s.keys.held() {
		return ""
	}
	s.failMu.Lock()
	defer s.failMu.Unlock()
	return s.failure.text
}

func (s *serviceAccountIssuer) name(ctx context.Context) string {
	issuer, _, err := s.keys.current(ctx)
	if err != nil {
		return ""
	}
	return issuer
}

func (s *serviceAccountIssuer) authenticate(ctx context.Context, tok *jwt.JSONWebToken, now time.Time) (node.Caller, error) {
	issuer := s.name(ctx)
	if issuer == "" {
		return node.Caller{}, errors.New("the cluster's ServiceAccount issuer is not known yet")
	}
	c, err := verifyToken(ctx, tok, s.keys, issuer, s.cfg.Audiences, s.cfg.MaxTokenLifetime, now)
	if err != nil {
		return node.Caller{}, err
	}
	var k struct {
		Kubernetes serviceAccountClaims `json:"kubernetes.io"`
	}
	if err := tok.UnsafeClaimsWithoutVerification(&k); err != nil {
		return node.Caller{}, err
	}
	sa := k.Kubernetes
	if sa.Namespace == "" || sa.ServiceAccount == nil || sa.ServiceAccount.Name == "" {
		return node.Caller{}, errors.New("the token names no ServiceAccount")
	}
	name := serviceAccountUserPrefix + sa.Namespace + ":" + sa.ServiceAccount.Name
	if c.std.Subject != name {
		return node.Caller{}, fmt.Errorf("the token's sub %q is not its ServiceAccount %q", c.std.Subject, name)
	}
	attributes := map[string][]string{}
	if sa.Pod != nil {
		attributes["authentication.kubernetes.io/pod-name"] = []string{sa.Pod.Name}
		attributes["authentication.kubernetes.io/pod-uid"] = []string{sa.Pod.UID}
	}
	if sa.Node != nil {
		attributes["authentication.kubernetes.io/node-name"] = []string{sa.Node.Name}
		attributes["authentication.kubernetes.io/node-uid"] = []string{sa.Node.UID}
	}
	if c.std.ID != "" {
		attributes["authentication.kubernetes.io/credential-id"] = []string{"JTI=" + c.std.ID}
	}
	return node.Caller{
		Name:       name,
		Source:     sourceOIDC,
		Issuer:     issuer,
		Groups:     []string{serviceAccountGroup, serviceAccountGroup + ":" + sa.Namespace},
		Attributes: attributes,
		Actor:      c.actor,
	}, nil
}
