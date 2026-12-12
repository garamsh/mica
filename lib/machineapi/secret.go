package machineapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/garamsh/mvmd/lib/sealed"
)

// SecretRequest is the body of PUT .../secrets/{name}: the value, sealed to a gateway key of the
// server's (ADR 0104), the destination hosts the egress gateway may put it in a request to (ADR
// 0081 item 6), whether it may also be put in a request's body and in its URL query, both off when
// absent (ADR 0083 item 5), and the provider that says what is put in (ADR 0083 item 4): fixed when
// absent, the value as it is; GitHubApp, an installation token of the App, the value being the
// App's private key; OAuthRefresh, an access token, the value being the refresh token. A PUT
// replaces all of it.
//
// Sealed is the value sealed with SealSecret, in base64, and KeyID the ID of the gateway key it is
// sealed to. Value is no field of spec release 7: a PUT that holds a plaintext value is refused,
// and the field is here so that the refusal is a FieldError and not an unknown field.
type SecretRequest struct {
	Value        string        `json:"value,omitempty"`
	Sealed       string        `json:"sealed"`
	KeyID        string        `json:"keyId"`
	Hosts        []string      `json:"hosts"`
	Body         bool          `json:"body,omitempty"`
	Query        bool          `json:"query,omitempty"`
	Provider     string        `json:"provider,omitempty"`
	GitHubApp    *GitHubApp    `json:"githubApp,omitempty"`
	OAuthRefresh *OAuthRefresh `json:"oauthRefresh,omitempty"`
	LLM          *LLM          `json:"llm,omitempty"`
}

// The providers of a secret.
const (
	// ProviderFixed puts the value in as it is. An absent provider is this one.
	ProviderFixed = "fixed"
	// ProviderGitHubApp puts in an installation token of the App GitHubApp names.
	ProviderGitHubApp = "githubApp"
	// ProviderOAuthRefresh puts in an access token the refresh token the value is obtains.
	ProviderOAuthRefresh = "oauthRefresh"
	// ProviderLLM puts the value, a model API's key, in only at the gateway's LLM listener, in
	// place of the placeholder a Machine sends there, for a model LLM allows (ADR 0111).
	ProviderLLM = "llm"
)

// The model APIs an LLM secret's key is for, which say the header the key goes in.
const (
	// LLMAnthropic puts the key in x-api-key.
	LLMAnthropic = "anthropic"
	// LLMOpenAI puts it in Authorization as a bearer token.
	LLMOpenAI = "openai"
)

// The bounds of an LLM secret.
const (
	// MaxAllowedModels is the most models an LLM secret allows.
	MaxAllowedModels = 64
	// MaxModel is the longest a model's name may be.
	MaxModel = 128
)

// LLM is the model API a ProviderLLM secret's key is for, one of LLMAnthropic and LLMOpenAI; the
// models a request may name, 1 to MaxAllowedModels; and the limits on one Machine's use of it.
type LLM struct {
	Provider      string     `json:"provider"`
	AllowedModels []string   `json:"allowedModels"`
	Limits        *LLMLimits `json:"limits,omitempty"`
}

// LLMLimits are the most requests one Machine sends a minute, and the most tokens, its requests'
// and its answers' together, it uses a day (UTC), through one LLM secret. A limit of 0, or absent
// limits, is none.
type LLMLimits struct {
	RequestsPerMinute int64 `json:"requestsPerMinute,omitempty"`
	TokensPerDay      int64 `json:"tokensPerDay,omitempty"`
}

// The client authentications of an OAuthRefresh (RFC 6749 §2.3.1).
const (
	ClientAuthBasic = "client_secret_basic"
	ClientAuthPost  = "client_secret_post"
	ClientAuthNone  = "none"
)

// MaxScope is the longest an OAuthRefresh's scope may be.
const MaxScope = 1024

// GitHubApp is the App and the installation a ProviderGitHubApp secret obtains tokens for, and the
// base URL of the GitHub API that issues them, https://api.github.com when absent.
type GitHubApp struct {
	AppID          int64  `json:"appId"`
	InstallationID int64  `json:"installationId"`
	API            string `json:"api,omitempty"`
}

// OAuthRefresh is what a ProviderOAuthRefresh secret obtains an access token with (RFC 6749 §6):
// the token endpoint, an https URL; the client's ID; how the client authenticates, always stated;
// the client's secret, sealed as the value is, to the same key, required by client_secret_basic
// and client_secret_post and refused with none, never answered; and an optional scope.
// ClientSecret, plaintext, is refused as SecretRequest's Value is.
type OAuthRefresh struct {
	TokenURL           string `json:"tokenUrl"`
	ClientID           string `json:"clientId"`
	ClientAuth         string `json:"clientAuth"`
	ClientSecret       string `json:"clientSecret,omitempty"`
	SealedClientSecret string `json:"sealedClientSecret,omitempty"`
	Scope              string `json:"scope,omitempty"`
}

// Secret is a secret as an answer gives it: neither the value nor its sealed bytes are returned,
// and an OAuthRefresh's SealedClientSecret is Redacted when it has one. KeyID is the gateway key
// the value is sealed to, and Provider is always stated.
type Secret struct {
	Name         string        `json:"name"`
	Hosts        []string      `json:"hosts"`
	KeyID        string        `json:"keyId"`
	Body         bool          `json:"body"`
	Query        bool          `json:"query"`
	Provider     string        `json:"provider"`
	GitHubApp    *GitHubApp    `json:"githubApp,omitempty"`
	OAuthRefresh *OAuthRefresh `json:"oauthRefresh,omitempty"`
	LLM          *LLM          `json:"llm,omitempty"`
}

// SecretList is the body of GET .../secrets: the caller's secrets, ordered by name.
type SecretList struct {
	Secrets []Secret `json:"secrets"`
}

// SecretBinding binds a placeholder the Machine sends to one of its caller's secrets by name: the
// egress gateway puts the secret's value in place of the placeholder (ADR 0081 items 6 and 7).
type SecretBinding struct {
	Placeholder string `json:"placeholder"`
	Secret      string `json:"secret"`
}

// The bounds of a secret and of a Machine's use of the gateway.
const (
	// MaxSecretBytes is the most bytes a secret's value holds, its UTF-8 bytes and not its
	// characters: it goes into a request header.
	MaxSecretBytes = 8192
	// MaxGatewayHosts is the most hosts a secret, or a Machine's gatewayHosts, names.
	MaxGatewayHosts = 256
	// MaxSecretBindings is the most placeholders a Machine binds.
	MaxSecretBindings = 64
	// MaxPlaceholder is the longest a placeholder may be.
	MaxPlaceholder = 256
)

// Clone returns r with no memory shared with it.
func (r SecretRequest) Clone() SecretRequest {
	r.Hosts = slices.Clone(r.Hosts)
	if r.GitHubApp != nil {
		a := *r.GitHubApp
		r.GitHubApp = &a
	}
	if r.OAuthRefresh != nil {
		o := *r.OAuthRefresh
		r.OAuthRefresh = &o
	}
	if r.LLM != nil {
		l := *r.LLM
		l.AllowedModels = slices.Clone(l.AllowedModels)
		if l.Limits != nil {
			m := *l.Limits
			l.Limits = &m
		}
		r.LLM = &l
	}
	return r
}

// Answer is the secret name as an answer gives it: everything r holds but its sealed value, and
// its sealed client secret, which is Redacted.
func (r SecretRequest) Answer(name string) Secret {
	r = r.Clone()
	if r.OAuthRefresh != nil {
		r.OAuthRefresh.ClientSecret = ""
		if r.OAuthRefresh.SealedClientSecret != "" {
			r.OAuthRefresh.SealedClientSecret = Redacted
		}
	}
	p := r.Provider
	if p == "" {
		p = ProviderFixed
	}
	return Secret{Name: name, Hosts: r.Hosts, KeyID: r.KeyID, Body: r.Body, Query: r.Query, Provider: p,
		GitHubApp: r.GitHubApp, OAuthRefresh: r.OAuthRefresh, LLM: r.LLM}
}

// Fields returns the fields of r that a seal binds (ADR 0104 item 5), for the caller's secret name.
func (r SecretRequest) Fields(caller, name string) sealed.Fields {
	f := sealed.Fields{Caller: caller, Name: name, Hosts: slices.Clone(r.Hosts), Body: r.Body, Query: r.Query, Provider: r.Provider}
	if a := r.GitHubApp; a != nil {
		f.GitHubApp = &sealed.GitHubApp{AppID: a.AppID, InstallationID: a.InstallationID, API: a.API}
	}
	if o := r.OAuthRefresh; o != nil {
		f.OAuthRefresh = &sealed.OAuthRefresh{TokenURL: o.TokenURL, ClientID: o.ClientID, ClientAuth: o.ClientAuth, Scope: o.Scope}
	}
	if l := r.LLM; l != nil {
		f.LLM = &sealed.LLM{Provider: l.Provider, AllowedModels: slices.Clone(l.AllowedModels)}
		if l.Limits != nil {
			f.LLM.RequestsPerMinute, f.LLM.TokensPerDay = l.Limits.RequestsPerMinute, l.Limits.TokensPerDay
		}
	}
	return f
}

// SealSecret returns r with value sealed to key for the caller's secret name, and for an
// oauthRefresh secret whose client authenticates, clientSecret too, under its own label, and r's
// KeyID set to key's. Every field of r a seal binds is set before it is sealed: a change of one
// after needs a new seal (ADR 0104 item 5). The caller is the common name of the caller's
// certificate.
func SealSecret(key GatewayKey, caller, name string, r SecretRequest, value, clientSecret []byte) (SecretRequest, error) {
	if key.Algorithm != sealed.Algorithm {
		return SecretRequest{}, fmt.Errorf("the gateway key %s is of the algorithm %q, not %s", key.ID, key.Algorithm, sealed.Algorithm)
	}
	r = r.Clone()
	f := r.Fields(caller, name)
	info, err := f.Info(sealed.ValueLabel)
	if err != nil {
		return SecretRequest{}, err
	}
	if r.Sealed, err = sealed.Seal(key.PublicKey, info, value); err != nil {
		return SecretRequest{}, err
	}
	if r.OAuthRefresh != nil && len(clientSecret) > 0 {
		if info, err = f.Info(sealed.ClientSecretLabel); err != nil {
			return SecretRequest{}, err
		}
		if r.OAuthRefresh.SealedClientSecret, err = sealed.Seal(key.PublicKey, info, clientSecret); err != nil {
			return SecretRequest{}, err
		}
	}
	r.Value, r.KeyID = "", sealed.KeyID(key.PublicKey)
	if r.OAuthRefresh != nil {
		r.OAuthRefresh.ClientSecret = ""
	}
	return r, nil
}

// CheckReplace refuses, with a FieldError, r as the PUT that replaces stored, the caller's secret
// name as it is held, when r carries the sealed bytes stored has, its value's or its client
// secret's, while it changes a field the seal binds: such a value no longer opens, and this is the
// one mismatch a server can see without the private key (ADR 0104 item 6).
func (r SecretRequest) CheckReplace(caller, name string, stored SecretRequest) error {
	next, err := r.Fields(caller, name).Info(sealed.ValueLabel)
	if err != nil {
		return invalid("sealed", "is sealed with fields that have no info: %v", err)
	}
	held, err := stored.Fields(caller, name).Info(sealed.ValueLabel)
	if err == nil && string(next) == string(held) {
		return nil
	}
	if r.Sealed == stored.Sealed {
		return invalid("sealed", "is the sealed value the secret holds, sealed with fields this PUT changes: a change of hosts, body, query, provider, githubApp or oauthRefresh needs a new seal")
	}
	if r.OAuthRefresh != nil && stored.OAuthRefresh != nil && r.OAuthRefresh.SealedClientSecret != "" &&
		r.OAuthRefresh.SealedClientSecret == stored.OAuthRefresh.SealedClientSecret {
		return invalid("oauthRefresh.sealedClientSecret", "is the sealed client secret the secret holds, sealed with fields this PUT changes: it needs a new seal")
	}
	return nil
}

// CheckKey refuses, with a FieldError, r whose keyId names none of keys, the gateway keys the
// server holds (ADR 0104 item 6).
func (r SecretRequest) CheckKey(keys []GatewayKey) error {
	if !slices.ContainsFunc(keys, func(k GatewayKey) bool { return k.ID == r.KeyID }) {
		return invalid("keyId", "names no gateway key of the server's: GET .../gateway-keys answers them")
	}
	return nil
}

// Check refuses, with a FieldError, a secret a PUT cannot take: a plaintext value or client
// secret, which a server never takes (ADR 0104 item 4); a sealed value that CheckSealed refuses,
// or a keyId that is not a key's ID; hosts that are not 1 to MaxGatewayHosts distinct gateway
// hosts; a provider that is none of the four, or whose fields are absent, are another provider's,
// or are not what checkGitHubApp, checkOAuthRefresh and checkLLM take. What a value holds is checked by the
// gateway that opens it, since nothing else can (ADR 0104 item 6). No refusal quotes a value.
func (r SecretRequest) Check() error {
	switch r.Provider {
	case "", ProviderFixed, ProviderGitHubApp, ProviderOAuthRefresh, ProviderLLM:
	default:
		return invalid("provider", "is none of %s, %s, %s and %s", ProviderFixed, ProviderGitHubApp, ProviderOAuthRefresh, ProviderLLM)
	}
	switch {
	case r.Value != "":
		return invalid("value", "is a plaintext value, which no server takes: a secret's value is sealed to a gateway key, in sealed")
	case r.OAuthRefresh != nil && r.OAuthRefresh.ClientSecret != "":
		return invalid("oauthRefresh.clientSecret", "is a plaintext client secret, which no server takes: it is sealed to the gateway key, in oauthRefresh.sealedClientSecret")
	}
	if err := CheckSealed("sealed", r.Sealed); err != nil {
		return err
	}
	switch {
	case !sealed.IsKeyID(r.KeyID):
		return invalid("keyId", "is not a gateway key's ID, the SHA-256 of its public key in lowercase hexadecimal")
	case len(r.Hosts) == 0:
		return invalid("hosts", "is empty: a secret is put in a request to the hosts it names only")
	}
	if err := checkHosts("hosts", r.Hosts); err != nil {
		return err
	}
	if r.Provider != ProviderGitHubApp && r.GitHubApp != nil {
		return invalid("githubApp", "is given for a secret whose provider is not %s", ProviderGitHubApp)
	}
	if r.Provider != ProviderOAuthRefresh && r.OAuthRefresh != nil {
		return invalid("oauthRefresh", "is given for a secret whose provider is not %s", ProviderOAuthRefresh)
	}
	if r.Provider != ProviderLLM && r.LLM != nil {
		return invalid("llm", "is given for a secret whose provider is not %s", ProviderLLM)
	}
	switch r.Provider {
	case ProviderGitHubApp:
		return checkGitHubApp(r.GitHubApp)
	case ProviderOAuthRefresh:
		return checkOAuthRefresh(r.OAuthRefresh)
	case ProviderLLM:
		return r.checkLLM()
	}
	return nil
}

// checkLLM refuses an llm secret whose LLM is absent; that names other than one host, or a host
// led by "*.", since the gateway sends each request to that one host; that is put in a body or a
// query, since the key goes in a header alone; whose LLM's provider is neither model API; whose
// models are not 1 to MaxAllowedModels distinct names of 1 to MaxModel visible ASCII characters
// with no quote or backslash; or whose limits are below 0 or above sealed.MaxJSONInteger.
func (r SecretRequest) checkLLM() error {
	l := r.LLM
	var limits LLMLimits
	if l != nil && l.Limits != nil {
		limits = *l.Limits
	}
	switch {
	case l == nil:
		return invalid("llm", "is absent: an %s secret names its model API and the models it allows", ProviderLLM)
	case len(r.Hosts) != 1 || strings.HasPrefix(r.Hosts[0], "*."):
		return invalid("hosts", "is not one host with no \"*.\": an %s secret's requests go to the one host it names", ProviderLLM)
	case r.Body || r.Query:
		return invalid("body", "or query is set: an %s secret's key goes in a header alone", ProviderLLM)
	case l.Provider != LLMAnthropic && l.Provider != LLMOpenAI:
		return invalid("llm.provider", "is neither %s nor %s", LLMAnthropic, LLMOpenAI)
	case len(l.AllowedModels) == 0 || len(l.AllowedModels) > MaxAllowedModels:
		return invalid("llm.allowedModels", "does not name 1 to %d models", MaxAllowedModels)
	case limits.RequestsPerMinute < 0 || limits.RequestsPerMinute > sealed.MaxJSONInteger:
		return invalid("llm.limits.requestsPerMinute", "is not 0 to %d", int64(sealed.MaxJSONInteger))
	case limits.TokensPerDay < 0 || limits.TokensPerDay > sealed.MaxJSONInteger:
		return invalid("llm.limits.tokensPerDay", "is not 0 to %d", int64(sealed.MaxJSONInteger))
	}
	for i, m := range l.AllowedModels {
		field := fmt.Sprintf("llm.allowedModels[%d]", i)
		switch {
		case !IsModel(m):
			return invalid(field, "is not 1 to %d visible ASCII characters with no quote or backslash", MaxModel)
		case slices.Contains(l.AllowedModels[:i], m):
			return invalid(field, "names %s twice", m)
		}
	}
	return nil
}

// IsModel reports whether m is a model's name as an LLM secret allows one: 1 to MaxModel visible
// ASCII characters with no quote or backslash.
func IsModel(m string) bool {
	return m != "" && len(m) <= MaxModel && !strings.ContainsFunc(m, func(c rune) bool { return c <= ' ' || c > '~' || c == '"' || c == '\\' })
}

// CheckSealed refuses, with a FieldError of field, what cannot be a value of at most
// MaxSecretBytes sealed with SealSecret: an empty one, one that is not standard base64 with its
// padding, and one whose bytes are too few for the encapsulated key and the tag, or too many.
func CheckSealed(field, v string) error {
	if v == "" {
		return invalid(field, "is empty: the value is sealed to a gateway key with SealSecret")
	}
	if sealed.CheckForm(v, MaxSecretBytes) != nil {
		return invalid(field, "is not standard base64 of an HPKE seal of 1 to %d bytes, its encapsulated key followed by its ciphertext", MaxSecretBytes)
	}
	return nil
}

// checkHTTPS refuses a URL that is not https with a host and no user, query or fragment.
func checkHTTPS(field, v string) error {
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" || len(v) > 2048 {
		return invalid(field, "is not an https URL of at most 2048 bytes with a host and no user, query or fragment")
	}
	return nil
}

func checkGitHubApp(a *GitHubApp) error {
	switch {
	case a == nil:
		return invalid("githubApp", "is absent: a %s secret names its App", ProviderGitHubApp)
	case a.AppID <= 0 || a.AppID > sealed.MaxJSONInteger:
		return invalid("githubApp.appId", "is not 1 to %d, the integers JSON carries exactly", int64(sealed.MaxJSONInteger))
	case a.InstallationID <= 0 || a.InstallationID > sealed.MaxJSONInteger:
		return invalid("githubApp.installationId", "is not 1 to %d, the integers JSON carries exactly", int64(sealed.MaxJSONInteger))
	case a.API == "":
		return nil
	}
	return checkHTTPS("githubApp.api", a.API)
}

func checkOAuthRefresh(o *OAuthRefresh) error {
	if o == nil {
		return invalid("oauthRefresh", "is absent: a %s secret names its token endpoint and client", ProviderOAuthRefresh)
	}
	if err := checkHTTPS("oauthRefresh.tokenUrl", o.TokenURL); err != nil {
		return err
	}
	switch {
	case o.ClientID == "" || len(o.ClientID) > MaxPlaceholder || strings.ContainsFunc(o.ClientID, func(c rune) bool { return c <= ' ' || c > '~' }):
		return invalid("oauthRefresh.clientId", "is not 1 to %d visible ASCII characters", MaxPlaceholder)
	case o.ClientAuth != ClientAuthBasic && o.ClientAuth != ClientAuthPost && o.ClientAuth != ClientAuthNone:
		return invalid("oauthRefresh.clientAuth", "is none of %s, %s and %s", ClientAuthBasic, ClientAuthPost, ClientAuthNone)
	case o.ClientAuth == ClientAuthNone && o.SealedClientSecret != "":
		return invalid("oauthRefresh.sealedClientSecret", "is given for a public client, whose clientAuth is %s", ClientAuthNone)
	case o.ClientAuth != ClientAuthNone && o.SealedClientSecret == "":
		return invalid("oauthRefresh.sealedClientSecret", "is empty: clientAuth %s needs one", o.ClientAuth)
	case o.ClientAuth != ClientAuthNone && CheckSealed("oauthRefresh.sealedClientSecret", o.SealedClientSecret) != nil:
		return CheckSealed("oauthRefresh.sealedClientSecret", o.SealedClientSecret)
	case len(o.Scope) > MaxScope || strings.ContainsFunc(o.Scope, func(c rune) bool { return c < ' ' || c > '~' || c == '"' || c == '\\' }):
		return invalid("oauthRefresh.scope", "is above %d bytes or holds a character RFC 6749 §3.3 does not allow", MaxScope)
	}
	return nil
}

// checkHosts refuses a list of gateway hosts above MaxGatewayHosts, a host CheckGatewayHost
// refuses, or one named twice.
func checkHosts(field string, hosts []string) error {
	if len(hosts) > MaxGatewayHosts {
		return invalid(field, "holds more than %d hosts", MaxGatewayHosts)
	}
	for i, h := range hosts {
		if err := CheckGatewayHost(h); err != nil {
			return invalid(fmt.Sprintf("%s[%d]", field, i), "%v", err)
		}
		if slices.Contains(hosts[:i], h) {
			return invalid(fmt.Sprintf("%s[%d]", field, i), "names %q twice", h)
		}
	}
	return nil
}

// CheckGatewayHost refuses a destination host the egress gateway does not take: a lowercase DNS
// name of 253 characters at most, its last label not all digits so that it is no address,
// optionally led by "*." (one or more labels) and followed by ":<port>", 1 to 65535 without a
// leading zero; 443 when absent (ADR 0081 item 3).
func CheckGatewayHost(h string) error {
	name, port, hasPort := strings.Cut(h, ":")
	if hasPort {
		p, err := strconv.ParseUint(port, 10, 16)
		if err != nil || p == 0 || strconv.FormatUint(p, 10) != port {
			return fmt.Errorf("%w: %q has no port of 1 to 65535", ErrInvalid, h)
		}
	}
	name = strings.TrimPrefix(name, "*.")
	labels := strings.Split(name, ".")
	if len(name) > 253 || slices.ContainsFunc(labels, func(l string) bool { return CheckName(l) != nil }) {
		return fmt.Errorf("%w: %q is not a lowercase DNS name, optionally led by \"*.\"", ErrInvalid, h)
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return fmt.Errorf("%w: %q ends in a label of digits alone, as an address does", ErrInvalid, h)
	}
	return nil
}

// checkGateway refuses the gateway hosts and the secret bindings of a spec as CheckGatewayHost and
// the bounds above do, a binding to a secret whose name is not a name, an empty placeholder, one
// above MaxPlaceholder or with a character other than visible ASCII, and a placeholder that is or
// holds another, since the gateway replaces each exact occurrence of one.
func (s Spec) checkGateway() error {
	if err := checkHosts("spec.gatewayHosts", s.GatewayHosts); err != nil {
		return err
	}
	if len(s.SecretBindings) > MaxSecretBindings {
		return invalid("spec.secretBindings", "holds more than %d bindings", MaxSecretBindings)
	}
	for i, b := range s.SecretBindings {
		f := fmt.Sprintf("spec.secretBindings[%d]", i)
		switch {
		case b.Placeholder == "" || len(b.Placeholder) > MaxPlaceholder ||
			strings.ContainsFunc(b.Placeholder, func(c rune) bool { return c <= ' ' || c > '~' }):
			return invalid(f+".placeholder", "is not 1 to %d visible ASCII characters", MaxPlaceholder)
		case CheckName(b.Secret) != nil:
			return invalid(f+".secret", "is not a DNS label")
		}
		for _, o := range s.SecretBindings[:i] {
			if strings.Contains(o.Placeholder, b.Placeholder) || strings.Contains(b.Placeholder, o.Placeholder) {
				return invalid(f+".placeholder", "is or holds another binding's placeholder, or another holds it")
			}
		}
	}
	return nil
}

func secretPath(name string) string { return "secrets/" + url.PathEscape(name) }

// PutSecret sets the caller's secret name to r, replacing what it held: created
// is true when this call made it. The answer never holds the value.
func (c *Client) PutSecret(ctx context.Context, name string, r SecretRequest) (s Secret, created bool, err error) {
	status, err := c.call(ctx, http.MethodPut, secretPath(name), nil, r, &s)
	return s, status == http.StatusCreated, err
}

// Secret returns the caller's secret name without its value.
func (c *Client) Secret(ctx context.Context, name string) (Secret, error) {
	var s Secret
	_, err := c.call(ctx, http.MethodGet, secretPath(name), nil, nil, &s)
	return s, err
}

// Secrets lists the caller's secrets, ordered by name, without their values.
func (c *Client) Secrets(ctx context.Context) ([]Secret, error) {
	var l SecretList
	_, err := c.call(ctx, http.MethodGet, "secrets", nil, nil, &l)
	return l.Secrets, err
}

// DeleteSecret removes the caller's secret name. A Machine that binds it keeps the binding, and the
// gateway refuses a request that needs the secret (ADR 0081 item 9).
func (c *Client) DeleteSecret(ctx context.Context, name string) error {
	_, err := c.call(ctx, http.MethodDelete, secretPath(name), nil, nil, nil)
	return err
}
