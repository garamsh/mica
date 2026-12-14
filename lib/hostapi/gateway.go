package hostapi

import "fmt"

// Gateway is what a Machine gives the host's egress gateway, fixed at its create or resume as its
// network policy is (naru ADR 0081): the id the gateway records its requests under (the Machine
// API's id of the Machine), the destination hosts it may reach through the gateway, and the
// placeholders it binds to its caller's secrets. Absent, the Machine reaches only the gateway, which
// forwards nothing for it.
type Gateway struct {
	ID       string           `json:"id"`
	Hosts    []string         `json:"hosts,omitempty"`
	Bindings []GatewayBinding `json:"bindings,omitempty"`
}

// GatewayBinding binds a placeholder, a string the Machine sends, to a secret: the caller that owns
// it and its name among that caller's secrets.
type GatewayBinding struct {
	Placeholder string `json:"placeholder"`
	Caller      string `json:"caller"`
	Secret      string `json:"secret"`
}

// CodeGatewayRefused is the Code of the 409 to a create or a resume whose gateway the host's egress
// gateway refuses, or names a secret the host has not been given; the message says which.
const CodeGatewayRefused = "gateway-refused"

// EgressStatus is the health of the host's egress gateway as GET /v1/host reports it: whether it
// answered its last health check holding the table hostd set.
type EgressStatus struct {
	Healthy bool `json:"healthy"`
}

// GatewaySecrets is the body of PUT /v1/egress/secrets: every secret the host's egress gateway may
// put in, whole, which replaces the set it held (naru ADR 0081 items 6 and 10). Revision orders the
// sets one sender sends: a set below the last the host took is refused with CodeStaleSecrets. Orch
// sends a host the secrets of the Machines it runs, and only those.
type GatewaySecrets struct {
	Revision int64           `json:"revision"`
	Secrets  []GatewaySecret `json:"secrets"`
}

// GatewaySecret is a secret as the gateway takes it, with every field its caller put (ADR 0083):
// the caller and the name that a GatewayBinding names it by, the destination hosts it may be put in
// for, its value sealed to the gateway key KeyID names (naru ADR 0104), its body and query opt-ins
// and its provider, with the provider's GitHubApp, OAuthRefresh or LLM. The host passes the sealed
// value to its gateway as it is, and cannot open it.
type GatewaySecret struct {
	Caller       string               `json:"caller"`
	Name         string               `json:"name"`
	Hosts        []string             `json:"hosts"`
	Sealed       SecretValue          `json:"sealed"`
	KeyID        string               `json:"keyId"`
	Body         bool                 `json:"body,omitempty"`
	Query        bool                 `json:"query,omitempty"`
	Provider     string               `json:"provider,omitempty"`
	GitHubApp    *GatewayGitHubApp    `json:"githubApp,omitempty"`
	OAuthRefresh *GatewayOAuthRefresh `json:"oauthRefresh,omitempty"`
	LLM          *GatewayLLM          `json:"llm,omitempty"`
}

// GatewayLLM is the model API an llm secret's key is for, the models a request through it may
// name, and the most requests a minute and tokens a day one Machine's requests may take, 0 for none.
type GatewayLLM struct {
	Provider          string   `json:"provider"`
	AllowedModels     []string `json:"allowedModels"`
	RequestsPerMinute int64    `json:"requestsPerMinute,omitempty"`
	TokensPerDay      int64    `json:"tokensPerDay,omitempty"`
}

// GatewayGitHubApp is the App and installation a githubApp secret obtains tokens for, and the base
// URL of the GitHub API that issues them, the gateway's default when empty.
type GatewayGitHubApp struct {
	AppID          int64  `json:"appId"`
	InstallationID int64  `json:"installationId"`
	API            string `json:"api,omitempty"`
}

// GatewayOAuthRefresh is the token endpoint and the client an oauthRefresh secret obtains access
// tokens with; the client's secret is sealed as the secret's value is, to the same key.
type GatewayOAuthRefresh struct {
	TokenURL           string      `json:"tokenUrl"`
	ClientID           string      `json:"clientId"`
	ClientAuth         string      `json:"clientAuth"`
	SealedClientSecret SecretValue `json:"sealedClientSecret,omitempty"`
	Scope              string      `json:"scope,omitempty"`
}

// String prints the client with its sealed secret as <set>. A pointer to the struct is printed by
// its fields, and not by their String, where a verb does not fit it, so the struct prints itself.
func (o GatewayOAuthRefresh) String() string {
	return fmt.Sprintf("{TokenURL:%s ClientID:%s ClientAuth:%s SealedClientSecret:%s Scope:%s}", o.TokenURL, o.ClientID, o.ClientAuth, o.SealedClientSecret, o.Scope)
}

// GoString is String, for %#v.
func (o GatewayOAuthRefresh) GoString() string { return o.String() }

// SecretValue is a secret's sealed value, or an OAuth client's sealed secret. It prints as <set>,
// never as itself, so one that reaches a log line or an error by mistake shows only that it is
// there: no log holds the sealed bytes either (naru ADR 0104 item 7).
type SecretValue string

// String returns "<set>", or "" for the empty value.
func (v SecretValue) String() string {
	if v == "" {
		return ""
	}
	return "<set>"
}

// GoString is String, for %#v.
func (v SecretValue) GoString() string { return v.String() }

// Format prints String under every verb, so a verb a string does not take, such as %d, prints no
// value either.
func (v SecretValue) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte(v.String())) }

// CodeStaleSecrets is the Code of the 409 to a set of secrets whose revision is below the last the
// host took.
const CodeStaleSecrets = "stale-secrets"
