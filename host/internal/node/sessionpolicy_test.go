package node_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/host/internal/node/nodeauth"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/computerapi/computer/v1alpha1/computertest"
	"github.com/garamsh/mica/lib/computerapi/dpop"
	"github.com/garamsh/mica/lib/computerapi/wire"
	"github.com/garamsh/mica/lib/nodeapi"
)

const (
	clusterIssuer = "https://kubernetes.default.svc"
	audience      = "sandbox-node-api"
	// jwtLeeway is how long the node API takes a token after its exp.
	jwtLeeway = time.Minute
)

// cluster is an API server that gives ServiceAccounts their tokens and decides by RBAC, and a decision
// server beside it. Both decide as policy does.
type cluster struct {
	t      *testing.T
	policy *node.SuitePolicy
	// sessions is that section of the node API's configuration.
	sessions string
	url      string
	caFile   string
	key      *ecdsa.PrivateKey
	// self is the node agent's own token, and serving the certificate both servers are served with.
	self    string
	serving tls.Certificate
}

func newCluster(t *testing.T) *cluster {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	c := &cluster{t: t, policy: &node.SuitePolicy{}, sessions: "{enabled: true}", key: key}
	c.self = c.token("mica-node", nil)
	answer := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]string{"issuer": clusterIssuer, "jwks_uri": clusterIssuer + "/openid/v1/jwks"})
	})
	mux.HandleFunc("GET /openid/v1/jwks", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Algorithm: string(jose.ES256), Use: "sig"}}})
	})
	mux.HandleFunc("GET /apis/agents.x-k8s.io/v1beta1/namespaces/{namespace}/sandboxes/{name}", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"metadata": map[string]any{"labels": map[string]string{"team": "a"}}})
	})
	mux.HandleFunc("POST /apis/authorization.k8s.io/v1/subjectaccessreviews", c.review)
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, map[string]any{"access_token": "at", "token_type": "Bearer", "expires_in": 3600})
	})
	mux.HandleFunc("POST /evaluation", c.evaluate)
	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	c.serving = srv.TLS.Certificates[0]
	c.url, c.caFile = srv.URL, c.file("ca.pem", pemOf("CERTIFICATE", srv.Certificate().Raw))
	return c
}

func pemOf(kind string, der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}))
}

func (c *cluster) file(name, content string) string {
	c.t.Helper()
	path := filepath.Join(c.t.TempDir(), name)
	require.NoError(c.t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

// token answers a token of the ServiceAccount team-a/name, whose claims change may change.
func (c *cluster) token(name string, change func(map[string]any)) string {
	c.t.Helper()
	now := time.Now()
	claims := map[string]any{
		"iss": clusterIssuer, "aud": audience, "sub": "system:serviceaccount:team-a:" + name,
		"iat": now.Add(-2 * time.Minute).Unix(), "exp": now.Add(50 * time.Minute).Unix(),
		"kubernetes.io": map[string]any{"namespace": "team-a", "serviceaccount": map[string]string{"name": name}},
	}
	if change != nil {
		change(claims)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: c.key}, (&jose.SignerOptions{}).WithHeader("kid", "k"))
	require.NoError(c.t, err)
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	require.NoError(c.t, err)
	return raw
}

func (c *cluster) decide(w http.ResponseWriter, r *http.Request, caller node.Caller, action nodeapi.Action, role string) (allowed, ok bool) {
	allowed, err := c.policy.Authorize(r.Context(), node.Access{Caller: caller, Action: action, Resource: node.Resource{Sandbox: node.TestSandbox, Role: role}})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
	return allowed, err == nil
}

// Kubernetes sees no actor, so there each caller of the suite is a ServiceAccount of its own.
var serviceAccounts = map[string]node.Caller{
	"agent": {Name: "alice", Actor: node.Actor{Subject: "bot-1"}}, "other": {Name: "alice", Actor: node.Actor{Subject: "bot-2"}},
	"bound": {Name: "alice", Actor: node.Actor{Subject: "bot-3"}}, "alice": {Name: "alice"}, "outsider": {Name: "outsider"},
}

func (c *cluster) review(w http.ResponseWriter, r *http.Request) {
	var review struct {
		Spec struct {
			User               string `json:"user"`
			ResourceAttributes struct {
				Namespace, Verb, Group, Resource, Subresource, Name string
			} `json:"resourceAttributes"`
		} `json:"spec"`
	}
	if !assert.NoError(c.t, json.NewDecoder(r.Body).Decode(&review)) {
		return
	}
	at := review.Spec.ResourceAttributes
	assert.Equal(c.t, []string{node.TestSandbox.Namespace, "agents.x-k8s.io", "sandboxes", node.TestSandbox.Name}, []string{at.Namespace, at.Group, at.Resource, at.Name})
	var role string
	action, known := map[string]nodeapi.Action{
		"get describe": nodeapi.Action(computerapi.ActionDescribe), "create process": nodeapi.Action(computerapi.ActionProcess),
		"create halt": nodeapi.Action(computerapi.ActionHalt), "delete halt": nodeapi.Action(computerapi.ActionResume),
		"create exec": nodeapi.ActionExec, "create terminal": nodeapi.ActionTerminal,
		"create pause": nodeapi.ActionPause, "create wake": nodeapi.ActionWake,
	}[at.Verb+" "+at.Subresource]
	if at.Verb == "create" && (at.Subresource == computerapi.RolePerson || at.Subresource == computerapi.RoleAgent) {
		action, role, known = nodeapi.Action(computerapi.ActionRoleAssume), at.Subresource, true
	}
	assert.True(c.t, known, "%s %s is asked by no scenario", at.Verb, at.Subresource)
	caller, known := serviceAccounts[strings.TrimPrefix(review.Spec.User, "system:serviceaccount:team-a:")]
	assert.True(c.t, known, review.Spec.User)
	if allowed, ok := c.decide(w, r, caller, action, role); ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"allowed": allowed}})
	}
}

func (c *cluster) evaluate(w http.ResponseWriter, r *http.Request) {
	var asked struct {
		Subject  struct{ ID string }
		Action   struct{ Name string }
		Resource struct {
			Type, ID   string
			Properties struct {
				Role   string
				Labels map[string]string
			}
		}
		Context struct {
			Actor struct{ ID string }
		}
	}
	if !assert.NoError(c.t, json.NewDecoder(r.Body).Decode(&asked)) {
		return
	}
	kind, id := "sandbox", node.TestSandbox.Namespace+"/"+node.TestSandbox.Name
	if role := asked.Resource.Properties.Role; role != "" {
		kind, id = computerapi.ResourceTypeRole, id+"/"+role
	}
	assert.Equal(c.t, []string{kind, id}, []string{asked.Resource.Type, asked.Resource.ID})
	assert.Equal(c.t, map[string]string{"team": "a"}, asked.Resource.Properties.Labels)
	caller := node.Caller{Name: strings.TrimPrefix(asked.Subject.ID, "system:serviceaccount:team-a:"), Actor: node.Actor{Subject: asked.Context.Actor.ID}}
	if allowed, ok := c.decide(w, r, caller, nodeapi.Action(asked.Action.Name), asked.Resource.Properties.Role); ok {
		_ = json.NewEncoder(w).Encode(map[string]any{"decision": allowed})
	}
}

// policyBy is what decides, and how the suite's callers are told apart by it.
type policyBy string

const (
	byDecisionServer policyBy = "AuthZEN"
	byRBAC           policyBy = "RBAC"
)

// credentials gives cfg those of the suite's callers. The agent's holds for agentHolds.
func (c *cluster) credentials(by policyBy, cfg *computertest.Config, agentHolds time.Duration) {
	c.t.Helper()
	of := func(serviceAccount string, change func(map[string]any)) computertest.Credential {
		return computertest.Credential{Token: c.token(serviceAccount, func(claims map[string]any) {
			if by == byDecisionServer {
				who := serviceAccounts[serviceAccount]
				claims["sub"] = "system:serviceaccount:team-a:" + who.Name
				claims["kubernetes.io"].(map[string]any)["serviceaccount"] = map[string]string{"name": who.Name}
				if who.Actor.Subject != "" {
					claims["act"] = map[string]any{"sub": who.Actor.Subject}
				}
			}
			if change != nil {
				change(claims)
			}
		})}
	}
	end := time.Now().Add(agentHolds).Truncate(time.Second)
	cfg.Agent = of("agent", func(claims map[string]any) { claims["exp"] = end.Add(-jwtLeeway).Unix() })
	cfg.Expire = func() func() computertest.Credential {
		time.Sleep(time.Until(end))
		return func() computertest.Credential { return of("agent", nil) }
	}
	cfg.OtherAgent, cfg.Person, cfg.Outsider = of("other", nil), of("alice", nil), of("outsider", nil)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(c.t, err)
	thumbprint, err := dpop.Thumbprint(&key.PublicKey)
	require.NoError(c.t, err)
	cfg.Bound = of("bound", func(claims map[string]any) { claims["cnf"] = map[string]any{"jkt": thumbprint} })
	cfg.Bound.Key = key
}

// serve serves TestSandbox by the node API's own Server with by set, and answers what the suite needs
// to know of it. A decision is kept for keeps.
func (c *cluster) serve(by policyBy, agentHolds, keeps time.Duration) computertest.Config {
	t := c.t
	t.Helper()
	decisions := fmt.Sprintf("cache: {allowTTL: %s, denyTTL: %s}", keeps, keeps)
	if by == byDecisionServer {
		decisions += fmt.Sprintf(", authzen: {url: %s, evaluationEndpoint: %s/evaluation, timeout: 1m, certificateAuthority: %s, client: {oauth2: {tokenURL: %s/token, clientID: mica-node, clientSecretFile: %s}}}",
			c.url, c.url, c.caFile, c.url, c.file("secret", "s"))
	}
	key, err := x509.MarshalPKCS8PrivateKey(c.serving.PrivateKey)
	require.NoError(t, err)
	config := c.file("mica-node.yaml", fmt.Sprintf("nodeAPI:\n  tls: {certFile: %s, keyFile: %s}\n  authorization: {%s}\n  sessions: %s\n",
		c.caFile, c.file("tls.key", pemOf("PRIVATE KEY", key)), decisions, c.sessions))
	api, err := nodeauth.NewAPIServer(c.url, c.caFile, c.file("token", c.self), "team-a")
	require.NoError(t, err)
	shim, pods := node.NewTestComputer(t)
	server, err := nodeauth.NewServer(t.Context(), nodeauth.Options{
		ConfigPath: config, NodeName: "node-1", Shim: shim, Pods: pods, Log: slog.New(slog.DiscardHandler),
		APIServer:   func() (*nodeauth.APIServer, error) { return api, nil },
		SessionsDir: t.TempDir(),
	})
	require.NoError(t, err)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- server.ServeListener(ctx, lis) }()
	t.Cleanup(func() {
		stop()
		assert.NoError(t, <-served)
	})
	roots := x509.NewCertPool()
	roots.AddCert(c.serving.Leaf)
	cfg := c.policy.Config(wire.Endpoint{
		URL: "https://" + lis.Addr().String() + "/v1/namespaces/" + node.TestSandbox.Namespace + "/sandboxes/" + node.TestSandbox.Name,
		TLS: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13},
	})
	c.credentials(by, &cfg, agentHolds)
	return cfg
}

// TestTheNodeAPIsServerPassesTheComputerContract runs the suite's scenarios for sessions against the
// node API with its own authentication, and with each of the two that decide. A decision is kept for as
// long as it can be, so that a renewal that used one kept would pass no scenario that takes a right.
func TestTheNodeAPIsServerPassesTheComputerContract(t *testing.T) {
	has := []string{computerapi.CapabilitySession, computerapi.CapabilityProcess}
	for _, by := range []policyBy{byDecisionServer, byRBAC} {
		for _, scenario := range computertest.Scenarios(computertest.PartSession) {
			if !scenario.Applies(computertest.Config{}, has) {
				continue
			}
			t.Run(string(by)+"/"+scenario.Name, func(t *testing.T) {
				t.Parallel()
				holds, keeps := 50*time.Minute, time.Minute
				switch scenario.Name {
				case "SessionNotRenewed":
					t.Skip("it waits minutes for what no policy decides, and is run with sessions elsewhere")
				case "CredentialExpiredOnMedia":
					holds = 5 * time.Second
				case "RoomForAPerson", "RightOfEachRequest":
					// They take a right that is not of a renewal.
					keeps = 0
				case "RequestLimit", "HaltPastAWaitingRequest", "ResumeBeforeAnotherHalt", "SessionResumeBeforeAnotherHalt", "ResumeAfterItsHalt":
					if by == byRBAC {
						t.Skip("it has a decision wait, and one of RBAC is waited for a quarter of a second")
					}
				}
				cfg := newCluster(t).serve(by, holds, keeps)
				if strings.HasPrefix(scenario.Name, "BoundToken") {
					// A node agent that just began refuses the proofs an earlier one may have taken.
					time.Sleep(7 * time.Second)
				}
				scenario.Check(t, cfg)
			})
		}
	}
}

// Sessions are served where the configuration turns them on, to a browser's page only where it lists
// the page's origin, and a node agent without them answers their paths as any it does not know.
func TestTheNodeAPIsServerServesSessionsAsItsConfigurationSays(t *testing.T) {
	const page = "https://screen.example.com"
	for _, tc := range []struct {
		name, sessions string
		described      int
		opened         map[string]int
	}{
		{"by default", "{}", http.StatusBadRequest, map[string]int{"": http.StatusBadRequest, page: http.StatusBadRequest}},
		{"off with an origin", "{origins: [" + page + "]}", http.StatusBadRequest, map[string]int{"": http.StatusBadRequest, page: http.StatusBadRequest}},
		{"on", "{enabled: true}", http.StatusOK, map[string]int{"": 0, page: http.StatusForbidden}},
		{"on with an origin", "{enabled: true, origins: [" + page + "]}", http.StatusOK, map[string]int{"": 0, page: 0, "https://other.example.com": http.StatusForbidden}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t)
			c.sessions = tc.sessions
			cfg := c.serve(byRBAC, 50*time.Minute, 0)
			header := http.Header{"Authorization": {"Bearer " + cfg.Agent.Token}}

			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, cfg.Endpoint.Path(computerapi.PathDescribe), nil)
			require.NoError(t, err)
			req.Header = header.Clone()
			resp, err := (&http.Client{Transport: cfg.Endpoint.Transport()}).Do(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
			assert.Equal(t, tc.described, resp.StatusCode, "describe")

			for origin, status := range tc.opened {
				from := header.Clone()
				if origin != "" {
					from.Set("Origin", origin)
				}
				conn, err := cfg.Endpoint.Dial(t.Context(), computerapi.PathControl, from, wire.MaxControl)
				if status == 0 {
					require.NoError(t, err, "a session from the origin %q", origin)
					require.NoError(t, conn.Close())
					continue
				}
				refused, ok := errors.AsType[*wire.RefusedError](err)
				require.True(t, ok, "a session from the origin %q gave %v", origin, err)
				assert.Equal(t, status, refused.Status, "a session from the origin %q", origin)
			}
		})
	}
}
