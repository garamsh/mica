package hostapi

import (
	"fmt"
	"time"
)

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

// The types of an EgressRecord.
const (
	// EgressSecretUse is the count of the values the gateway put in for a Machine's requests of a
	// secret to a host in a minute: Host, Minute and Count.
	EgressSecretUse = "secret-use"
	// EgressSealFailure is a secret of a Machine whose sealed value the gateway could not open:
	// Reason and At.
	EgressSealFailure = "seal-failure"
	// EgressLLMUsage is a Machine's use of an LLM secret for a model in a minute: Model, Minute,
	// Requests, InputTokens, OutputTokens and Refused.
	EgressLLMUsage = "llm-usage"
	// EgressLLMLimit is a request of a Machine past a limit of an LLM secret: Model, Limit, At and
	// RetryAfter.
	EgressLLMLimit = "llm-limit"
)

// EgressRecord is one record the host's egress gateway made and the host keeps for orch (naru ADR
// 0104 item 10). Machine is the Machine's id and Secret the name of its caller's secret. Seq is the
// host's own sequence, which only grows. A record holds no value, sealed value, placeholder,
// header, path or query.
type EgressRecord struct {
	Seq          int64     `json:"seq"`
	Type         string    `json:"type"`
	Machine      string    `json:"machine"`
	Secret       string    `json:"secret"`
	Host         string    `json:"host,omitempty"`
	Model        string    `json:"model,omitempty"`
	Minute       time.Time `json:"minute,omitzero"`
	Count        int64     `json:"count,omitempty"`
	Requests     int64     `json:"requests,omitempty"`
	InputTokens  int64     `json:"inputTokens,omitempty"`
	OutputTokens int64     `json:"outputTokens,omitempty"`
	Refused      int64     `json:"refused,omitempty"`
	Reason       string    `json:"reason,omitempty"`
	Limit        string    `json:"limit,omitempty"`
	At           time.Time `json:"at,omitzero"`
	RetryAfter   time.Time `json:"retryAfter,omitzero"`
}

// EgressRecords is the body of GET /v1/egress/records?after=N: the records after the host's
// sequence N, oldest first. The host forgets the records up to N, which the reader keeps, so a
// reader that stores the last Seq it took with what it appended reads each record once.
type EgressRecords struct {
	// ID names the ledger the sequences are of. A host whose file was lost makes another ledger, which
	// numbers from 1: a reader that holds another ID reads from 0.
	ID      string         `json:"id"`
	Records []EgressRecord `json:"records"`
}
