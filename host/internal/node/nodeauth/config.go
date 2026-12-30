// Package nodeauth serves the node API (ADR 0125): it reads the node agent's
// nodeAPI settings, authenticates a caller by an OIDC/JWT bearer token or a
// client certificate, authorizes each call by an AuthZEN decision server or
// by a Kubernetes SubjectAccessReview, and serves it all over TLS 1.3.
package nodeauth

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/garamsh/mica/lib/nodeapi"
)

// Defaults of ADR 0125 items 3 and 8.
const (
	defaultAudience         = "sandbox-node-api"
	defaultMaxTokenLifetime = time.Hour
	defaultDecisionTimeout  = 250 * time.Millisecond
	defaultDecisionTTL      = 5 * time.Second
	maxDecisionTTL          = 60 * time.Second
	defaultCacheSize        = 4096
)

// File is the node agent's configuration file: its nodeAPI section, read
// again when the file changes, and the address its metrics are served on,
// read once at start.
type File struct {
	// MetricsAddress, when set, is the host:port mica-node serves its metrics
	// on, at /metrics over plain HTTP in the Prometheus exposition
	// (workspace.md §The node agent's telemetry). It carries no
	// authentication, so it names an address only the scraper reaches. Empty
	// serves none; a change takes a restart.
	MetricsAddress string `yaml:"metricsAddress"`
	NodeAPI        Config `yaml:"nodeAPI"`
}

// Config is the nodeAPI section (ADR 0125 item 10). Load answers it with its
// defaults applied and every rule checked.
type Config struct {
	TLS            KeyPair        `yaml:"tls"`
	Authentication Authentication `yaml:"authentication"`
	Authorization  Authorization  `yaml:"authorization"`
	Preview        Preview        `yaml:"preview"`
	Sessions       Sessions       `yaml:"sessions"`
}

// Sessions sets whether the node API serves describe and the sessions of the
// Computer contract. It is read once at start.
type Sessions struct {
	Enabled bool `yaml:"enabled"`
	// Origins are those whose pages in a browser may open a session, such as
	// https://screen.example.com; none may by default (CC-43).
	Origins []string `yaml:"origins"`
}

func (s Sessions) check() error {
	for i, origin := range s.Origins {
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.Scheme+"://"+u.Host != origin || !asBrowserWrites(u) {
			return fmt.Errorf("origins[%d]: %q is not an origin as a browser sends it, such as https://screen.example.com", i, origin)
		}
	}
	return nil
}

// asBrowserWrites answers whether an origin's host and port are written as a
// browser does: a name in lower case and ASCII, in its xn-- form where it has
// other letters, and no port that is the scheme's own.
func asBrowserWrites(origin *url.URL) bool {
	if strings.HasSuffix(origin.Host, ":") || origin.Port() == map[string]string{"https": "443", "http": "80"}[origin.Scheme] {
		return false
	}
	return !strings.ContainsFunc(origin.Host, func(r rune) bool { return r > unicode.MaxASCII || unicode.IsUpper(r) })
}

// Preview sets how an exposed port's preview URL is made (ADR 0166).
type Preview struct {
	// URLTemplate is the URL with the placeholders {port} and {sandbox},
	// such as https://{port}-{sandbox}.preview.example.com/; empty answers
	// exposed ports without a URL.
	URLTemplate string `yaml:"urlTemplate"`
	// URLs is URLTemplate parsed, which Load fills.
	URLs nodeapi.URLTemplate `yaml:"-"`
}

// KeyPair is a certificate and its key, PEM files.
type KeyPair struct {
	CertFile string `yaml:"certFile"`
	KeyFile  string `yaml:"keyFile"`
}

// Authentication lists the credential sources a caller may present.
type Authentication struct {
	ServiceAccount ServiceAccountIssuer `yaml:"serviceAccount"`
	JWT            []JWTIssuer          `yaml:"jwt"`
	X509           []X509Source         `yaml:"x509"`
	SPIFFE         []SPIFFESource       `yaml:"spiffe"`
}

// ServiceAccountIssuer is the cluster's own service account issuer, read from
// the API server. Enabled is a pointer so that its absence reads as true.
type ServiceAccountIssuer struct {
	Enabled          *bool         `yaml:"enabled"`
	Audiences        []string      `yaml:"audiences"`
	MaxTokenLifetime time.Duration `yaml:"maxTokenLifetime"`
}

// On answers whether the cluster's issuer is accepted.
func (s ServiceAccountIssuer) On() bool { return s.Enabled == nil || *s.Enabled }

// JWTIssuer is an OIDC issuer whose bearer tokens are accepted, in the shape
// of kube-apiserver's structured authentication configuration without CEL.
type JWTIssuer struct {
	Issuer           Issuer        `yaml:"issuer"`
	ClaimMappings    ClaimMappings `yaml:"claimMappings"`
	MaxTokenLifetime time.Duration `yaml:"maxTokenLifetime"`
}

// Issuer names an OIDC issuer and how to reach its keys.
type Issuer struct {
	URL                  string   `yaml:"url"`
	DiscoveryURL         string   `yaml:"discoveryURL"`
	Audiences            []string `yaml:"audiences"`
	CertificateAuthority string   `yaml:"certificateAuthority"`
}

// ClaimMappings says which claims make the caller.
type ClaimMappings struct {
	Username PrefixedClaim  `yaml:"username"`
	Groups   *PrefixedClaim `yaml:"groups"`
	Extra    []ExtraClaim   `yaml:"extra"`
}

// PrefixedClaim is a claim and the prefix its value takes. Prefix is a
// pointer because it must be set explicitly, if only to "".
type PrefixedClaim struct {
	Claim  string  `yaml:"claim"`
	Prefix *string `yaml:"prefix"`
}

// ExtraClaim passes a claim's value on as the attribute Key.
type ExtraClaim struct {
	Key   string `yaml:"key"`
	Claim string `yaml:"claim"`
}

// X509Source is an operator's CA whose client certificates are accepted.
type X509Source struct {
	Name                 string       `yaml:"name"`
	CertificateAuthority string       `yaml:"certificateAuthority"`
	Username             X509Username `yaml:"username"`
}

// UsernameFrom is the part of a certificate a caller's name is taken from.
type UsernameFrom string

const (
	FromCommonName UsernameFrom = "commonName"
	FromDNSName    UsernameFrom = "dnsName"
	FromURI        UsernameFrom = "uri"
)

// X509Username says where a certificate's caller name comes from.
type X509Username struct {
	From   UsernameFrom `yaml:"from"`
	Prefix *string      `yaml:"prefix"`
}

// SPIFFESource is a trust domain whose X.509-SVIDs are accepted, its bundle
// from a file or from the SPIFFE Workload API.
type SPIFFESource struct {
	TrustDomain       string `yaml:"trustDomain"`
	BundleFile        string `yaml:"bundleFile"`
	WorkloadAPISocket string `yaml:"workloadAPISocket"`
}

// Authorization says who decides and how decisions are kept.
type Authorization struct {
	AuthZEN AuthZEN       `yaml:"authzen"`
	Cache   DecisionCache `yaml:"cache"`
}

// AuthZEN is the decision server; an empty URL leaves the built-in rule,
// Kubernetes RBAC.
type AuthZEN struct {
	URL                  string        `yaml:"url"`
	EvaluationEndpoint   string        `yaml:"evaluationEndpoint"`
	Timeout              time.Duration `yaml:"timeout"`
	CertificateAuthority string        `yaml:"certificateAuthority"`
	Client               AuthZENClient `yaml:"client"`
}

// AuthZENClient is how the node agent authenticates to the decision server:
// exactly one of the three.
type AuthZENClient struct {
	TLS                 *KeyPair            `yaml:"tls"`
	OAuth2              *OAuth2Client       `yaml:"oauth2"`
	ServiceAccountToken *ServiceAccountUser `yaml:"serviceAccountToken"`
}

// OAuth2Client is an OAuth 2.0 client credentials grant (RFC 6749 §4.4).
type OAuth2Client struct {
	TokenURL         string   `yaml:"tokenURL"`
	ClientID         string   `yaml:"clientID"`
	ClientSecretFile string   `yaml:"clientSecretFile"`
	Scopes           []string `yaml:"scopes"`
}

// ServiceAccountUser is a ServiceAccount token of the node agent's own,
// requested for Audience.
type ServiceAccountUser struct {
	Audience string `yaml:"audience"`
}

// DecisionCache bounds how long and how many decisions are kept. The TTLs
// are pointers so that an explicit 0, no caching, differs from unset.
type DecisionCache struct {
	AllowTTL *time.Duration `yaml:"allowTTL"`
	DenyTTL  *time.Duration `yaml:"denyTTL"`
	Size     int            `yaml:"size"`
}

// Load reads the configuration file at path and answers its nodeAPI section.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read the node agent's configuration: %w", err)
	}
	return Parse(data)
}

// Parse answers the nodeAPI section of a configuration file's contents, with
// defaults applied, refusing an unknown key or a broken rule.
func Parse(data []byte) (Config, error) {
	f, err := parseFile(data)
	if err != nil {
		return Config{}, err
	}
	c := f.NodeAPI
	if err := c.complete(); err != nil {
		return Config{}, fmt.Errorf("nodeAPI: %w", err)
	}
	return c, nil
}

// LoadMetricsAddress reads the configuration file at path and answers its
// metricsAddress, refusing one that is not a host and a port.
func LoadMetricsAddress(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read the node agent's configuration: %w", err)
	}
	f, err := parseFile(data)
	if err != nil {
		return "", err
	}
	if f.MetricsAddress != "" {
		if _, _, err := net.SplitHostPort(f.MetricsAddress); err != nil {
			return "", fmt.Errorf("metricsAddress %q is not a host:port: %w", f.MetricsAddress, err)
		}
	}
	return f.MetricsAddress, nil
}

// parseFile decodes a configuration file's contents, refusing an unknown
// key.
func parseFile(data []byte) (File, error) {
	var f File
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return File{}, fmt.Errorf("parse the node agent's configuration: %w", err)
	}
	return f, nil
}

// complete applies defaults and checks every rule of ADR 0125 item 10.
func (c *Config) complete() error {
	if c.TLS.CertFile == "" || c.TLS.KeyFile == "" {
		return errors.New("tls.certFile and tls.keyFile are required")
	}
	a := &c.Authentication
	if a.ServiceAccount.On() {
		if len(a.ServiceAccount.Audiences) == 0 {
			a.ServiceAccount.Audiences = []string{defaultAudience}
		}
		if a.ServiceAccount.MaxTokenLifetime == 0 {
			a.ServiceAccount.MaxTokenLifetime = defaultMaxTokenLifetime
		}
	}
	if !a.ServiceAccount.On() && len(a.JWT) == 0 && len(a.X509) == 0 && len(a.SPIFFE) == 0 {
		return errors.New("authentication accepts no credential")
	}
	issuers := map[string]bool{}
	for i := range a.JWT {
		if err := a.JWT[i].complete(); err != nil {
			return fmt.Errorf("authentication.jwt[%d]: %w", i, err)
		}
		if issuers[a.JWT[i].Issuer.URL] {
			return fmt.Errorf("authentication.jwt[%d]: issuer %s is listed twice", i, a.JWT[i].Issuer.URL)
		}
		issuers[a.JWT[i].Issuer.URL] = true
	}
	names := map[string]bool{}
	for i, s := range a.X509 {
		if err := s.check(); err != nil {
			return fmt.Errorf("authentication.x509[%d]: %w", i, err)
		}
		if names[s.Name] {
			return fmt.Errorf("authentication.x509[%d]: name %q is listed twice", i, s.Name)
		}
		names[s.Name] = true
	}
	domains := map[string]bool{}
	for i, s := range a.SPIFFE {
		if err := s.check(); err != nil {
			return fmt.Errorf("authentication.spiffe[%d]: %w", i, err)
		}
		if domains[s.TrustDomain] {
			return fmt.Errorf("authentication.spiffe[%d]: trust domain %q is listed twice", i, s.TrustDomain)
		}
		domains[s.TrustDomain] = true
	}
	if err := c.Authorization.AuthZEN.complete(); err != nil {
		return fmt.Errorf("authorization.authzen: %w", err)
	}
	if err := c.Sessions.check(); err != nil {
		return fmt.Errorf("sessions.%w", err)
	}
	urls, err := nodeapi.ParseURLTemplate(c.Preview.URLTemplate)
	if err != nil {
		return fmt.Errorf("preview.urlTemplate: %w", err)
	}
	c.Preview.URLs = urls
	return c.Authorization.Cache.complete()
}

func (j *JWTIssuer) complete() error {
	if err := httpsURL(j.Issuer.URL); err != nil {
		return fmt.Errorf("issuer.url: %w", err)
	}
	if j.Issuer.DiscoveryURL != "" {
		if err := httpsURL(j.Issuer.DiscoveryURL); err != nil {
			return fmt.Errorf("issuer.discoveryURL: %w", err)
		}
	}
	if len(j.Issuer.Audiences) == 0 {
		return errors.New("issuer.audiences is empty")
	}
	m := &j.ClaimMappings
	if m.Username.Claim == "" {
		m.Username.Claim = "sub"
	}
	if m.Username.Prefix == nil {
		return errors.New("claimMappings.username.prefix must be set, if only to \"\"")
	}
	if m.Groups != nil {
		if m.Groups.Claim == "" {
			return errors.New("claimMappings.groups.claim is empty")
		}
		if m.Groups.Prefix == nil {
			return errors.New("claimMappings.groups.prefix must be set, if only to \"\"")
		}
	}
	keys := map[string]bool{}
	for i, e := range m.Extra {
		if e.Key == "" || e.Claim == "" || e.Key != strings.ToLower(e.Key) {
			return fmt.Errorf("claimMappings.extra[%d]: key must be lowercase and key and claim set", i)
		}
		if keys[e.Key] {
			return fmt.Errorf("claimMappings.extra[%d]: key %q is listed twice", i, e.Key)
		}
		keys[e.Key] = true
	}
	if j.MaxTokenLifetime == 0 {
		j.MaxTokenLifetime = defaultMaxTokenLifetime
	}
	return nil
}

func (s X509Source) check() error {
	if s.Name == "" || s.CertificateAuthority == "" {
		return errors.New("name and certificateAuthority are required")
	}
	switch s.Username.From {
	case FromCommonName, FromDNSName, FromURI:
	default:
		return fmt.Errorf("username.from %q is not commonName, dnsName or uri", s.Username.From)
	}
	if s.Username.Prefix == nil {
		return errors.New("username.prefix must be set, if only to \"\"")
	}
	return nil
}

func (s SPIFFESource) check() error {
	if s.TrustDomain == "" {
		return errors.New("trustDomain is required")
	}
	if (s.BundleFile == "") == (s.WorkloadAPISocket == "") {
		return errors.New("exactly one of bundleFile and workloadAPISocket is required")
	}
	return nil
}

func (z *AuthZEN) complete() error {
	if z.URL == "" {
		if z.EvaluationEndpoint != "" || z.Client != (AuthZENClient{}) {
			return errors.New("evaluationEndpoint or client is set without url")
		}
		return nil
	}
	if err := httpsURL(z.URL); err != nil {
		return fmt.Errorf("url: %w", err)
	}
	if z.EvaluationEndpoint != "" {
		if err := httpsURL(z.EvaluationEndpoint); err != nil {
			return fmt.Errorf("evaluationEndpoint: %w", err)
		}
	}
	if z.Timeout == 0 {
		z.Timeout = defaultDecisionTimeout
	}
	set := 0
	if z.Client.TLS != nil {
		set++
		if z.Client.TLS.CertFile == "" || z.Client.TLS.KeyFile == "" {
			return errors.New("client.tls needs certFile and keyFile")
		}
	}
	if o := z.Client.OAuth2; o != nil {
		set++
		if err := httpsURL(o.TokenURL); err != nil {
			return fmt.Errorf("client.oauth2.tokenURL: %w", err)
		}
		if o.ClientID == "" || o.ClientSecretFile == "" {
			return errors.New("client.oauth2 needs clientID and clientSecretFile")
		}
	}
	if s := z.Client.ServiceAccountToken; s != nil {
		set++
		if s.Audience == "" {
			return errors.New("client.serviceAccountToken.audience is empty")
		}
	}
	if set != 1 {
		return errors.New("client must set exactly one of tls, oauth2 and serviceAccountToken")
	}
	return nil
}

func (d *DecisionCache) complete() error {
	for _, ttl := range []**time.Duration{&d.AllowTTL, &d.DenyTTL} {
		if *ttl == nil {
			v := defaultDecisionTTL
			*ttl = &v
		}
		if **ttl < 0 || **ttl > maxDecisionTTL {
			return fmt.Errorf("authorization.cache: a TTL of %s is outside 0 to 60s", **ttl)
		}
	}
	if d.Size < 0 {
		return errors.New("authorization.cache.size is negative")
	}
	if d.Size == 0 {
		d.Size = defaultCacheSize
	}
	return nil
}

// httpsURL refuses anything but an absolute https URL.
func httpsURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("%q is not an https URL", raw)
	}
	return nil
}
