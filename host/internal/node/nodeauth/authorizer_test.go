package nodeauth

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/computerapi"
	"github.com/garamsh/mica/lib/nodeapi"
)

func access(caller string, action nodeapi.Action) node.Access {
	return node.Access{
		Caller:        node.Caller{Name: caller, Source: "oidc", Issuer: "https://idp", Groups: []string{"ops"}, Attributes: map[string][]string{"team": {"infra"}}},
		Action:        action,
		Resource:      node.Resource{Sandbox: nodeapi.Sandbox{Namespace: "team-a", Name: "ws-1"}, PodUID: "uid-1"},
		RequestID:     "req-1",
		RemoteAddress: "10.0.0.9:5555",
	}
}

func cacheConfig(allow, deny time.Duration, size int) DecisionCache {
	return DecisionCache{AllowTTL: &allow, DenyTTL: &deny, Size: size}
}

func TestSubjectAccessReview_AsksTheVerbOnTheActionsSubresource(t *testing.T) {
	fake, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	fake.setAllow(func(r sarBody) bool { return r.Spec.User == "alice" })
	authz := newAuthorizer(&subjectAccessReview{api: api}, nil, time.Second, cacheConfig(0, 0, 10))

	for _, tc := range []struct {
		action           nodeapi.Action
		verb, subresorce string
	}{
		{nodeapi.ActionWake, "create", "wake"},
		{nodeapi.ActionExec, "create", "exec"},
		{nodeapi.ActionFileRead, "get", "files"},
		{nodeapi.ActionFileWrite, "update", "files"},
		{nodeapi.ActionPortList, "get", "ports"},
		{nodeapi.ActionPortClose, "delete", "ports"},
		{nodeapi.ActionPortProxy, "create", "proxy"},
	} {
		allowed, err := authz.Authorize(t.Context(), access("alice", tc.action))
		require.NoError(t, err)
		assert.True(t, allowed)
		got := fake.reviews[len(fake.reviews)-1]
		assert.Equal(t, &sarResource{Namespace: "team-a", Verb: tc.verb, Group: "agents.x-k8s.io", Resource: "sandboxes", Subresource: tc.subresorce, Name: "ws-1"}, got.Spec.ResourceAttributes)
		assert.Equal(t, []string{"ops"}, got.Spec.Groups)
		assert.Equal(t, map[string][]string{"team": {"infra"}}, got.Spec.Extra)
	}
	allowed, err := authz.Authorize(t.Context(), access("bob", nodeapi.ActionWake))
	require.NoError(t, err)
	assert.False(t, allowed)
}

func TestAuthorizer_CachesAllowAndDenyButNotFailure(t *testing.T) {
	fake, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	authz := newAuthorizer(&subjectAccessReview{api: api}, nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))

	_, err := authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.Error(t, err, "a failed review refuses")
	fake.setAllow(func(r sarBody) bool { return r.Spec.User == "alice" })
	allowed, err := authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err)
	assert.True(t, allowed, "the failure was not cached")
	require.Equal(t, int32(2), fake.sarCalls.Load())

	for range 3 {
		_, _ = authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
		_, _ = authz.Authorize(t.Context(), access("bob", nodeapi.ActionWake))
	}
	assert.Equal(t, int32(3), fake.sarCalls.Load(), "the allow and the refusal are each asked once")

	_, _ = authz.Authorize(t.Context(), access("alice", nodeapi.ActionPause))
	assert.Equal(t, int32(4), fake.sarCalls.Load(), "another action is another decision")
}

func TestSubjectAccessReview_AsksTheComputerContractsTable(t *testing.T) {
	fake, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	fake.setAllow(func(sarBody) bool { return true })
	d := &subjectAccessReview{api: api}
	for _, tc := range []struct {
		action            computerapi.Action
		role, device      string
		verb, subresource string
	}{
		{computerapi.ActionDescribe, "", "", "get", "describe"},
		{computerapi.ActionRoleAssume, computerapi.RolePerson, "", "create", "person"},
		{computerapi.ActionRoleAssume, computerapi.RoleAgent, "", "create", "agent"},
		{computerapi.ActionDeviceWatch, "", "monitor", "get", "monitor"},
		{computerapi.ActionDeviceControl, "", "keyboard", "update", "keyboard"},
		{computerapi.ActionProcess, "", "", "create", "process"},
		{computerapi.ActionHalt, "", "", "create", "halt"},
		{computerapi.ActionResume, "", "", "delete", "halt"},
	} {
		a := access("alice", nodeapi.Action(tc.action))
		a.Resource.Role = tc.role
		a.ActionProperties = map[string]string{computerapi.PropertyDevice: tc.device}
		allowed, err := d.decide(t.Context(), a)
		require.NoError(t, err)
		assert.True(t, allowed)
		got := fake.reviews[len(fake.reviews)-1].Spec.ResourceAttributes
		assert.Equal(t, &sarResource{Namespace: "team-a", Verb: tc.verb, Group: "agents.x-k8s.io", Resource: "sandboxes", Subresource: tc.subresource, Name: "ws-1"}, got)
	}

	asked := len(fake.reviews)
	for _, a := range []struct {
		action       computerapi.Action
		role, device string
	}{
		{computerapi.ActionRoleAssume, "", ""}, {computerapi.ActionRoleAssume, "exec", ""}, {computerapi.ActionProcess, computerapi.RoleAgent, ""},
		{computerapi.ActionDeviceWatch, "", ""}, {computerapi.ActionDeviceControl, "", "exec"},
	} {
		wrong := access("alice", nodeapi.Action(a.action))
		wrong.Resource.Role = a.role
		wrong.ActionProperties = map[string]string{computerapi.PropertyDevice: a.device}
		_, err := d.decide(t.Context(), wrong)
		assert.Error(t, err, "%s on the role %q", a.action, a.role)
	}
	assert.Len(t, fake.reviews, asked, "what has no verb is not asked")
}

func TestAuthorizer_AFreshAccessIsDecidedPastTheCache(t *testing.T) {
	fake, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	fake.setAllow(func(sarBody) bool { return true })
	authz := newAuthorizer(&subjectAccessReview{api: api}, nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	kept := access("alice", nodeapi.Action(computerapi.ActionProcess))
	fresh := kept
	fresh.Fresh = true
	allowed, err := authz.Authorize(t.Context(), kept)
	require.NoError(t, err)
	require.True(t, allowed)

	fake.setAllow(func(sarBody) bool { return false })
	allowed, err = authz.Authorize(t.Context(), kept)
	require.NoError(t, err)
	assert.True(t, allowed, "the control: the allow is kept")
	allowed, err = authz.Authorize(t.Context(), fresh)
	require.NoError(t, err)
	assert.False(t, allowed)
	allowed, err = authz.Authorize(t.Context(), kept)
	require.NoError(t, err)
	assert.False(t, allowed, "the fresh refusal took the place of the allow")

	fake.setAllow(nil)
	_, err = authz.Authorize(t.Context(), fresh)
	assert.Error(t, err, "no decision is not answered by the one kept")
}

func TestAuthorizer_AFreshAnswerThatIsNotKeptEndsTheOneBeforeIt(t *testing.T) {
	for name, ttl := range map[string][2]time.Duration{"a refusal": {time.Minute, 0}, "an allow": {0, time.Minute}} {
		t.Run(name, func(t *testing.T) {
			answer := name == "a refusal"
			authz := newAuthorizer(deciderFunc(func(context.Context, node.Access) (bool, error) { return answer, nil }),
				nil, time.Second, cacheConfig(ttl[0], ttl[1], 10))
			kept := access("alice", nodeapi.Action(computerapi.ActionProcess))
			fresh := kept
			fresh.Fresh = true
			ask := func(a node.Access) bool {
				allowed, err := authz.Authorize(t.Context(), a)
				require.NoError(t, err)
				return allowed
			}
			before := ask(kept)
			answer = !answer
			require.Equal(t, before, ask(kept), "the control: the first answer is kept")
			require.Equal(t, answer, ask(fresh))
			assert.Equal(t, answer, ask(kept))
		})
	}
}

func TestAuthorizer_CachesADecisionByItsRole(t *testing.T) {
	authz := newAuthorizer(deciderFunc(func(_ context.Context, a node.Access) (bool, error) {
		return a.Resource.Role == computerapi.RoleAgent, nil
	}), nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	for role, want := range map[string]bool{computerapi.RoleAgent: true, computerapi.RolePerson: false} {
		a := access("alice", nodeapi.Action(computerapi.ActionRoleAssume))
		a.Resource.Role = role
		for range 2 {
			allowed, err := authz.Authorize(t.Context(), a)
			require.NoError(t, err)
			assert.Equal(t, want, allowed, role)
		}
	}
}

func TestDecisionCache_ExpiresAndStaysBounded(t *testing.T) {
	c := newDecisionCache(time.Minute, 0, 2)
	clock := time.Now()
	c.now = func() time.Time { return clock }
	k := func(name string) decisionKey { return keyOf(access(name, nodeapi.ActionWake)) }

	c.put(k("denied"), false)
	_, ok := c.get(k("denied"))
	assert.False(t, ok, "a deny TTL of 0 caches no refusal")

	c.put(k("a"), true)
	c.put(k("b"), true)
	_, _ = c.get(k("a"))
	c.put(k("c"), true)
	_, ok = c.get(k("b"))
	assert.False(t, ok, "the least recently used is dropped past the size")
	_, ok = c.get(k("a"))
	assert.True(t, ok)

	clock = clock.Add(time.Minute)
	_, ok = c.get(k("a"))
	assert.False(t, ok, "an allow ends at its TTL")
}

// slowDecider answers after a delay unless its context ends first.
type slowDecider struct{ delay time.Duration }

func (s slowDecider) decide(ctx context.Context, _ node.Access) (bool, error) {
	select {
	case <-time.After(s.delay):
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

func TestAuthorizer_TimeBudgetRefuses(t *testing.T) {
	authz := newAuthorizer(slowDecider{delay: time.Second}, nil, 50*time.Millisecond, cacheConfig(time.Minute, time.Minute, 10))
	start := time.Now()
	_, err := authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 500*time.Millisecond)

	fast := newAuthorizer(slowDecider{delay: time.Millisecond}, nil, 50*time.Millisecond, cacheConfig(time.Minute, time.Minute, 10))
	allowed, err := fast.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err, "the control answers within the budget")
	assert.True(t, allowed)
}

// fakePDP is an AuthZEN decision server: its metadata, its evaluation
// endpoint and an OAuth 2.0 token endpoint.
type fakePDP struct {
	srv       *httptest.Server
	caFile    string
	decision  atomic.Value
	asked     []evaluation
	tokens    atomic.Int32
	lastToken atomic.Value
}

func newFakePDP(t *testing.T) *fakePDP {
	t.Helper()
	p := &fakePDP{}
	p.decision.Store(`true`)
	mux := http.NewServeMux()
	p.srv = httptest.NewTLSServer(mux)
	t.Cleanup(p.srv.Close)
	mux.HandleFunc("GET /.well-known/authzen-configuration", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{"policy_decision_point": p.srv.URL, "access_evaluation_endpoint": p.srv.URL + "/access/v1/evaluation"})
	})
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		id, secret, ok := r.BasicAuth()
		if !ok || id != "mica-node" || secret != "s3cret" || r.FormValue("grant_type") != "client_credentials" {
			http.Error(w, `{"error":"invalid_client"}`, http.StatusUnauthorized)
			return
		}
		n := p.tokens.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-" + string(rune('0'+n)), "token_type": "Bearer", "expires_in": 300})
	})
	mux.HandleFunc("POST /access/v1/evaluation", func(w http.ResponseWriter, r *http.Request) {
		p.lastToken.Store(r.Header.Get("Authorization"))
		var e evaluation
		if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p.asked = append(p.asked, e)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"decision":` + p.decision.Load().(string) + `,"context":{"reason_admin":{"en":"policy 7"}}}`))
	})
	p.caFile = writeFile(t, t.TempDir(), "pdp-ca.pem", certPEM(p.srv.Certificate()))
	return p
}

func newTestAuthZEN(t *testing.T, p *fakePDP) *authZEN {
	t.Helper()
	cfg := AuthZEN{
		URL:                  p.srv.URL,
		Timeout:              time.Second,
		CertificateAuthority: p.caFile,
		Client: AuthZENClient{OAuth2: &OAuth2Client{
			TokenURL: p.srv.URL + "/token", ClientID: "mica-node",
			ClientSecretFile: writeFile(t, t.TempDir(), "secret", []byte("s3cret\n")),
			Scopes:           []string{"authzen"},
		}},
	}
	z, err := newAuthZEN(cfg, nil, "node-1", slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return z
}

func TestAuthZEN_SendsTheAccessEvaluationOfADR0125(t *testing.T) {
	p := newFakePDP(t)
	z := newTestAuthZEN(t, p)
	allowed, err := z.decide(t.Context(), access("alice", nodeapi.ActionExec))
	require.NoError(t, err)
	assert.True(t, allowed)
	require.Len(t, p.asked, 1)
	e := p.asked[0]
	assert.Equal(t, "caller", e.Subject.Type)
	assert.Equal(t, "alice", e.Subject.ID)
	assert.Equal(t, map[string]any{"source": "oidc", "issuer": "https://idp", "groups": []any{"ops"}, "attributes": map[string]any{"team": []any{"infra"}}}, e.Subject.Properties)
	assert.Equal(t, entity{Type: "sandbox", ID: "team-a/ws-1", Properties: map[string]any{"namespace": "team-a", "name": "ws-1", "uid": "uid-1", "labels": map[string]any{}}}, e.Resource)
	assert.Equal(t, action{Name: "sandbox.exec"}, e.Action)
	assert.Equal(t, "req-1", e.Context["request_id"])
	assert.Equal(t, "10.0.0.9:5555", e.Context["remote_address"])
	assert.Equal(t, "node-1", e.Context["node"])
	_, err = time.Parse(time.RFC3339, e.Context["time"].(string))
	assert.NoError(t, err)
	assert.Equal(t, "Bearer at-1", p.lastToken.Load(), "the client credentials token is sent")

	_, err = z.decide(t.Context(), access("alice", nodeapi.ActionExec))
	require.NoError(t, err)
	assert.Equal(t, int32(1), p.tokens.Load(), "the access token is reused while it lasts")
}

func TestAuthZEN_ContextCarriesTheCallersActorWhenItHasOne(t *testing.T) {
	p := newFakePDP(t)
	z := newTestAuthZEN(t, p)
	with := access("alice", nodeapi.ActionExec)
	with.Caller.Actor = node.Actor{Issuer: "https://bots.example", Subject: "bot-1"}
	_, err := z.decide(t.Context(), with)
	require.NoError(t, err)
	_, err = z.decide(t.Context(), access("alice", nodeapi.ActionExec))
	require.NoError(t, err)
	noIssuer := access("alice", nodeapi.ActionExec)
	noIssuer.Caller.Actor = node.Actor{Subject: "bot-2"}
	_, err = z.decide(t.Context(), noIssuer)
	require.NoError(t, err)
	require.Len(t, p.asked, 3)
	assert.Equal(t, map[string]any{"type": "bot", "id": "bot-1", "properties": map[string]any{"iss": "https://bots.example"}}, p.asked[0].Context["actor"])
	assert.Equal(t, map[string]any{"type": "bot", "id": "bot-2"}, p.asked[2].Context["actor"])
	assert.Equal(t, "alice", p.asked[0].Subject.ID, "the subject is the caller either way")
	assert.NotContains(t, p.asked[1].Context, "actor")
	assert.Equal(t, "alice", p.asked[1].Subject.ID)
}

func TestAuthZEN_ARoleIsAResourceOfItsOwn(t *testing.T) {
	p := newFakePDP(t)
	z := newTestAuthZEN(t, p)
	a := access("alice", nodeapi.Action(computerapi.ActionRoleAssume))
	a.Resource.Role = computerapi.RolePerson
	a.Resource.Labels = map[string]string{"tier": "gold"}
	_, err := z.decide(t.Context(), a)
	require.NoError(t, err)
	require.Len(t, p.asked, 1)
	assert.Equal(t, entity{Type: "sandbox-role", ID: "team-a/ws-1/person", Properties: map[string]any{
		"namespace": "team-a", "name": "ws-1", "uid": "uid-1", "labels": map[string]any{"tier": "gold"}, "role": "person",
	}}, p.asked[0].Resource)
	assert.Equal(t, action{Name: "sandbox.role.assume"}, p.asked[0].Action)
}

func TestAuthZEN_FileActionCarriesItsPath(t *testing.T) {
	p := newFakePDP(t)
	z := newTestAuthZEN(t, p)
	a := access("alice", nodeapi.ActionFileWrite)
	a.ActionProperties = map[string]string{nodeapi.PropertyPath: "/work/a.txt"}
	_, err := z.decide(t.Context(), a)
	require.NoError(t, err)
	require.Len(t, p.asked, 1)
	assert.Equal(t, action{Name: "sandbox.file.write", Properties: map[string]any{"path": "/work/a.txt"}}, p.asked[0].Action)
}

func TestAuthorizer_CachesAFileDecisionByItsPath(t *testing.T) {
	var asked atomic.Int32
	authz := newAuthorizer(deciderFunc(func(_ context.Context, a node.Access) (bool, error) {
		asked.Add(1)
		return a.ActionProperties[nodeapi.PropertyPath] == "/work/ok", nil
	}), nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	at := func(path string) node.Access {
		a := access("alice", nodeapi.ActionFileRead)
		a.ActionProperties = map[string]string{nodeapi.PropertyPath: path}
		return a
	}
	allowed, err := authz.Authorize(t.Context(), at("/work/ok"))
	require.NoError(t, err)
	assert.True(t, allowed)
	allowed, err = authz.Authorize(t.Context(), at("/etc/shadow"))
	require.NoError(t, err)
	assert.False(t, allowed, "an allow for one path is not reused for another")
	_, _ = authz.Authorize(t.Context(), at("/work/ok"))
	assert.Equal(t, int32(2), asked.Load())
}

func TestAuthorizer_CachesADeviceDecisionByItsDevice(t *testing.T) {
	authz := newAuthorizer(deciderFunc(func(_ context.Context, a node.Access) (bool, error) {
		return a.ActionProperties[computerapi.PropertyDevice] == "pointer", nil
	}), nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	for device, want := range map[string]bool{"pointer": true, "keyboard": false} {
		a := access("alice", nodeapi.Action(computerapi.ActionDeviceControl))
		a.ActionProperties = map[string]string{computerapi.PropertyDevice: device}
		allowed, err := authz.Authorize(t.Context(), a)
		require.NoError(t, err)
		assert.Equal(t, want, allowed, "an allow for one device is not reused for another")
	}
}

func TestAuthorizer_CachesAPortDecisionByItsPort(t *testing.T) {
	var asked atomic.Int32
	authz := newAuthorizer(deciderFunc(func(_ context.Context, a node.Access) (bool, error) {
		asked.Add(1)
		return a.ActionProperties[nodeapi.PropertyPort] == "5173", nil
	}), nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	at := func(port string) node.Access {
		a := access("alice", nodeapi.ActionPortProxy)
		a.ActionProperties = map[string]string{nodeapi.PropertyPort: port}
		return a
	}
	allowed, err := authz.Authorize(t.Context(), at("5173"))
	require.NoError(t, err)
	assert.True(t, allowed)
	allowed, err = authz.Authorize(t.Context(), at("22"))
	require.NoError(t, err)
	assert.False(t, allowed, "an allow for one port is not reused for another")
	_, _ = authz.Authorize(t.Context(), at("5173"))
	assert.Equal(t, int32(2), asked.Load())
}

func TestAuthZEN_OnlyABooleanTrueAllows(t *testing.T) {
	p := newFakePDP(t)
	z := newTestAuthZEN(t, p)
	for body, want := range map[string]bool{`true`: true, `false`: false} {
		p.decision.Store(body)
		allowed, err := z.decide(t.Context(), access("alice", nodeapi.ActionWake))
		require.NoError(t, err)
		assert.Equal(t, want, allowed)
	}
	for _, body := range []string{`"true"`, `null`, `1`} {
		p.decision.Store(body)
		_, err := z.decide(t.Context(), access("alice", nodeapi.ActionWake))
		assert.Error(t, err, "a malformed decision %s is no decision", body)
	}
}

func TestAuthZEN_ServiceAccountTokenIsRequestedForTheAudience(t *testing.T) {
	p := newFakePDP(t)
	fake, api := newFakeAPIServer(t, "https://kubernetes.default.svc")
	z, err := newAuthZEN(AuthZEN{
		URL: p.srv.URL, EvaluationEndpoint: p.srv.URL + "/access/v1/evaluation", Timeout: time.Second,
		CertificateAuthority: p.caFile, Client: AuthZENClient{ServiceAccountToken: &ServiceAccountUser{Audience: "pdp.example.com"}},
	}, api, "node-1", slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	_, err = z.decide(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err)
	assert.Equal(t, "Bearer requested-for-pdp.example.com", p.lastToken.Load())
	assert.Equal(t, []string{"pdp.example.com"}, fake.tokenAuds)
}

// labelsSetup is an authorizer that asks a fake decision server and reads
// labels from a fake API server, as the node agent does with AuthZEN set.
type labelsSetup struct {
	pdp   *fakePDP
	api   *fakeAPIServer
	authz *Authorizer
}

func newLabelsSetup(t *testing.T) *labelsSetup {
	t.Helper()
	s := &labelsSetup{pdp: newFakePDP(t)}
	var api *APIServer
	s.api, api = newFakeAPIServer(t, "https://kubernetes.default.svc")
	s.authz = newAuthorizer(newTestAuthZEN(t, s.pdp), api, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	return s
}

func TestAuthorizer_SendsTheSandboxsLabelsToTheDecisionServer(t *testing.T) {
	s := newLabelsSetup(t)
	s.api.setSandbox("team-a", "ws-1", map[string]string{"garam.sh/org": "acme", "tier": "gold"})

	allowed, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionExec))
	require.NoError(t, err)
	assert.True(t, allowed)
	require.Len(t, s.pdp.asked, 1)
	assert.Equal(t, map[string]any{"garam.sh/org": "acme", "tier": "gold"}, s.pdp.asked[0].Resource.Properties["labels"])

	require.Equal(t, 1, s.api.sandboxReadCount())
	read := s.api.sandboxReads[0]
	assert.Equal(t, "0", read.URL.Query().Get("resourceVersion"), "the read is served from the API server's cache")
	assert.Contains(t, read.Header.Get("Accept"), "as=PartialObjectMetadata", "only the metadata is asked for")
}

func TestAuthorizer_ADecisionOnChangedLabelsIsNotReused(t *testing.T) {
	s := newLabelsSetup(t)
	s.api.setSandbox("team-a", "ws-1", map[string]string{"tier": "gold"})

	for range 2 {
		_, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
		require.NoError(t, err)
	}
	require.Len(t, s.pdp.asked, 1, "the same labels reuse the decision")

	s.api.setSandbox("team-a", "ws-1", map[string]string{"tier": "bronze"})
	s.pdp.decision.Store(`false`)
	allowed, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err)
	assert.False(t, allowed, "the decision made on the old labels is not used")
	require.Len(t, s.pdp.asked, 2)
	assert.Equal(t, map[string]any{"tier": "bronze"}, s.pdp.asked[1].Resource.Properties["labels"])
	assert.Equal(t, 3, s.api.sandboxReadCount(), "the labels are read at every call")
}

func TestAuthorizer_ASandboxTheNodeDoesNotRunHasNoLabels(t *testing.T) {
	s := newLabelsSetup(t)
	s.api.setSandbox("team-a", "ws-1", map[string]string{"tier": "gold"})
	notRun := access("alice", nodeapi.ActionWake)
	notRun.Resource.PodUID = ""

	_, err := s.authz.Authorize(t.Context(), notRun)
	require.NoError(t, err)
	require.Len(t, s.pdp.asked, 1)
	assert.Equal(t, map[string]any{}, s.pdp.asked[0].Resource.Properties["labels"])
	assert.Zero(t, s.api.sandboxReadCount(), "nothing is read for a Sandbox the node does not run")
}

func TestAuthorizer_ASandboxTheClusterDoesNotHoldHasNoLabels(t *testing.T) {
	s := newLabelsSetup(t)

	_, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err)
	require.Len(t, s.pdp.asked, 1)
	assert.Equal(t, map[string]any{}, s.pdp.asked[0].Resource.Properties["labels"])
}

func TestAuthorizer_ALabelReadThatFailsRefuses(t *testing.T) {
	s := newLabelsSetup(t)
	s.api.setSandbox("team-a", "ws-1", map[string]string{"tier": "gold"})
	s.api.setSandboxStatus(http.StatusForbidden)

	_, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "403")
	assert.Empty(t, s.pdp.asked, "no decision is asked without the labels")

	s.api.setSandboxStatus(0)
	allowed, err := s.authz.Authorize(t.Context(), access("alice", nodeapi.ActionWake))
	require.NoError(t, err)
	assert.True(t, allowed, "the failure was not cached")
}

// deciderFunc is a decider of a function, for the test.
type deciderFunc func(context.Context, node.Access) (bool, error)

func (f deciderFunc) decide(ctx context.Context, a node.Access) (bool, error) { return f(ctx, a) }

// groupDecider allows a caller in the group admins and counts its calls.
type groupDecider struct{ calls int }

func (d *groupDecider) decide(_ context.Context, a node.Access) (bool, error) {
	d.calls++
	return slices.Contains(a.Caller.Groups, "admins"), nil
}

func TestAuthorizer_ADecisionIsNotReusedForACallerOfOtherGroupsOrAttributes(t *testing.T) {
	d := &groupDecider{}
	authz := newAuthorizer(d, nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	as := func(groups []string, attributes map[string][]string) node.Access {
		a := access("alice", nodeapi.ActionWake)
		a.Caller.Groups, a.Caller.Attributes = groups, attributes
		return a
	}

	allowed, err := authz.Authorize(t.Context(), as([]string{"admins"}, nil))
	require.NoError(t, err)
	require.True(t, allowed)
	allowed, err = authz.Authorize(t.Context(), as([]string{"admins"}, nil))
	require.NoError(t, err)
	assert.True(t, allowed)
	assert.Equal(t, 1, d.calls, "the same groups reuse the decision, in any order")
	_, err = authz.Authorize(t.Context(), as([]string{"ops", "admins"}, nil))
	require.NoError(t, err)
	_, err = authz.Authorize(t.Context(), as([]string{"admins", "ops"}, nil))
	require.NoError(t, err)
	assert.Equal(t, 2, d.calls)

	allowed, err = authz.Authorize(t.Context(), as([]string{"viewers"}, nil))
	require.NoError(t, err)
	assert.False(t, allowed, "the allow of alice in admins is not given to alice in viewers")
	assert.Equal(t, 3, d.calls)

	_, err = authz.Authorize(t.Context(), as([]string{"admins"}, map[string][]string{"team": {"infra"}}))
	require.NoError(t, err)
	assert.Equal(t, 4, d.calls, "other attributes are another decision")
}

func TestAuthorizer_ADecisionIsNotReusedForAnotherActorOfTheSameCaller(t *testing.T) {
	var asked atomic.Int32
	authz := newAuthorizer(deciderFunc(func(_ context.Context, a node.Access) (bool, error) {
		asked.Add(1)
		return a.Caller.Actor.Subject == "bot-1", nil
	}), nil, time.Second, cacheConfig(time.Minute, time.Minute, 10))
	as := func(issuer, actor string) node.Access {
		a := access("alice", nodeapi.ActionWake)
		a.Caller.Actor = node.Actor{Issuer: issuer, Subject: actor}
		return a
	}

	allowed, err := authz.Authorize(t.Context(), as("https://bots.example", "bot-1"))
	require.NoError(t, err)
	require.True(t, allowed)
	allowed, err = authz.Authorize(t.Context(), as("https://bots.example", "bot-2"))
	require.NoError(t, err)
	assert.False(t, allowed, "the allow of bot-1 is not given to bot-2 of the same owner")
	allowed, err = authz.Authorize(t.Context(), as("", ""))
	require.NoError(t, err)
	assert.False(t, allowed, "nor to the owner without an actor")
	assert.Equal(t, int32(3), asked.Load())
	_, err = authz.Authorize(t.Context(), as("https://other.example", "bot-1"))
	require.NoError(t, err)
	assert.Equal(t, int32(4), asked.Load(), "an actor of another issuer is another actor")
	_, err = authz.Authorize(t.Context(), as("https://bots.example", "bot-1"))
	require.NoError(t, err)
	assert.Equal(t, int32(4), asked.Load(), "the same actor reuses its decision")
}
