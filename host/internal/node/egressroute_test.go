package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/garamsh/sluice/egressapi"
	"github.com/garamsh/sluice/sealed"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeRoutes holds the cluster's EgressRoutes and the Secrets of the
// gateway's namespace, and keeps each status written, as JSON, in written.
type fakeRoutes struct {
	items   []workspaceapi.EgressRoute
	secrets map[string]Secret
	written []string
}

func (f *fakeRoutes) EgressRoutes(context.Context) ([]workspaceapi.EgressRoute, error) {
	out := make([]workspaceapi.EgressRoute, len(f.items))
	for i := range f.items {
		f.items[i].DeepCopyInto(&out[i])
	}
	return out, nil
}

func (f *fakeRoutes) Secret(_ context.Context, namespace, name string) (Secret, error) {
	s, ok := f.secrets[namespace+"/"+name]
	if !ok {
		return Secret{}, ErrSecretNotFound
	}
	data := map[string][]byte{}
	for k, v := range s.Data {
		data[k] = bytes.Clone(v)
	}
	return Secret{ResourceVersion: s.ResourceVersion, Data: data}, nil
}

func (f *fakeRoutes) SetEgressRouteStatus(_ context.Context, r *workspaceapi.EgressRoute) error {
	b, err := json.Marshal(r.Status)
	if err != nil {
		return err
	}
	f.written = append(f.written, string(b))
	for i := range f.items {
		if f.items[i].Name == r.Name {
			f.items[i].Status = r.DeepCopy().Status
		}
	}
	return nil
}

// ready answers the Ready condition of the route name.
func (f *fakeRoutes) ready(t *testing.T, name string) metav1.Condition {
	t.Helper()
	for _, r := range f.items {
		if r.Name == name {
			c := meta.FindStatusCondition(r.Status.Conditions, workspaceapi.ConditionRouteReady)
			require.NotNil(t, c, "the route %s has a Ready condition", name)
			return *c
		}
	}
	t.Fatalf("no route %s", name)
	return metav1.Condition{}
}

// The credentials of the tests. Each is a value the gateway takes.
const (
	anthropicKey = "sk-ant-api03-test-credential-ANTHROPIC"
	githubToken  = "ghp_test-credential-GITHUB"
)

func llmRoute(name, secret string) workspaceapi.EgressRoute {
	return workspaceapi.EgressRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: workspaceapi.EgressRouteSpec{
			Hosts:     []string{"api.anthropic.com"},
			LLM:       &workspaceapi.EgressRouteLLM{Provider: "anthropic", AllowedModels: []string{"claude-opus-5-5"}, Limits: &workspaceapi.EgressRouteLLMLimits{TokensPerDay: 1000}},
			SecretRef: &workspaceapi.EgressRouteSecretRef{Name: secret, Key: "key"},
		},
	}
}

func apiRoute(name, secret string) workspaceapi.EgressRoute {
	return workspaceapi.EgressRoute{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: workspaceapi.EgressRouteSpec{
			Hosts:      []string{"api.github.com"},
			PathPrefix: "/repos/garamsh/",
			SecretRef:  &workspaceapi.EgressRouteSecretRef{Name: secret, Key: "key"},
		},
	}
}

// routeFixture is the routes anthropic and github, each with its Secret in
// the gateway's namespace, and unused, which no policy names; team-a/web
// names the first two and absent, which no route is.
func routeFixture() *fakeRoutes {
	return &fakeRoutes{
		items: []workspaceapi.EgressRoute{llmRoute("anthropic", "anthropic-key"), apiRoute("github", "github-token"), apiRoute("unused", "github-token")},
		secrets: map[string]Secret{
			"sluice/anthropic-key": {ResourceVersion: "1", Data: map[string][]byte{"key": []byte(anthropicKey)}},
			"sluice/github-token":  {ResourceVersion: "1", Data: map[string][]byte{"key": []byte(githubToken)}},
		},
	}
}

func newRouteEgress(t *testing.T, routes *fakeRoutes, log *slog.Logger) (*Egress, *fakeGateway, *fakePolicies) {
	t.Helper()
	e, gw, policies, _ := newEgressWith(t, "web", routes, log)
	policies.items[0].Spec.Routes = []string{"anthropic", "github", "absent"}
	return e, gw, policies
}

func TestEgress_BindsTheRoutesItsPolicyNamesWithTheirCredentialsSealedToTheGatewaysKey(t *testing.T) {
	routes := routeFixture()
	e, gw, _ := newRouteEgress(t, routes, testLog())
	require.NoError(t, e.sync(t.Context()))

	table := gw.table(t)
	require.Len(t, table.Secrets, 2, "the routes the policy names and that exist; not unused, which no workspace binds")
	assert.Equal(t, egressapi.SecretRef{Caller: RouteCaller, Name: "anthropic"}, table.Secrets[0].SecretRef)
	assert.Equal(t, egressapi.SecretRef{Caller: RouteCaller, Name: "github"}, table.Secrets[1].SecretRef)
	assert.Equal(t, []egressapi.Binding{
		{Placeholder: "{sandbox-route:anthropic}", Secret: table.Secrets[0].SecretRef},
		{Placeholder: "{sandbox-route:github}", Secret: table.Secrets[1].SecretRef},
	}, table.Workspaces[0].Bindings)
	assert.Equal(t, []string{"example.org", "*.github.com", "example.org:80", "api.anthropic.com", "api.github.com"}, table.Workspaces[0].Hosts,
		"the policy's hosts, then the routes' hosts it lacks")

	ws := gw.workspace(t, vmAddress)
	llm, ok := ws.LLMBinding("anthropic")
	require.True(t, ok, "the anthropic route is an LLM binding")
	assert.Empty(t, llm.Lacks)
	assert.Equal(t, egressapi.Value(anthropicKey), llm.Value, "the gateway opens the value from the route's Secret")
	require.Len(t, ws.Bindings, 1)
	assert.Equal(t, egressapi.Value(githubToken), ws.Bindings[0].Value)
}

// The key is put in only where its route allows: the route's hosts, path
// prefix and models. Each refusal has its control, the route's own host,
// path or model.
func TestEgress_BindsARoutesCredentialOnlyForItsHostsPathAndModels(t *testing.T) {
	e, gw, _ := newRouteEgress(t, routeFixture(), testLog())
	require.NoError(t, e.sync(t.Context()))
	ws := gw.workspace(t, vmAddress)

	llm, ok := ws.LLMBinding("anthropic")
	require.True(t, ok)
	assert.True(t, llm.Allows("api.anthropic.com", 443))
	assert.False(t, llm.Allows("example.org", 443), "a host the workspace reaches but the route does not name")
	assert.True(t, llm.LLM.Allows("claude-opus-5-5"))
	assert.False(t, llm.LLM.Allows("claude-haiku-5-5"), "a model the route does not allow")
	assert.EqualValues(t, 1000, llm.LLM.Limits.TokensPerDay)

	api := ws.Bindings[0]
	assert.True(t, api.Allows("api.github.com", 443) && api.AllowsPath("/repos/garamsh/mica"))
	assert.False(t, api.Allows("evil.github.com", 443), "a host *.github.com lets the workspace reach, which the route does not name")
	assert.False(t, api.AllowsPath("/repos/other/mica"), "a path outside the route's prefix")
}

func TestEgress_WritesEachRoutesReadyConditionAndBindsOnlyTheReadyOnes(t *testing.T) {
	both := apiRoute("both", "github-token")
	both.Spec.Connection = "github"
	neither := apiRoute("neither", "")
	neither.Spec.SecretRef = nil
	connection := apiRoute("connection", "")
	connection.Spec.SecretRef, connection.Spec.Connection = nil, "github"
	twoHosts := llmRoute("two-hosts", "anthropic-key")
	twoHosts.Spec.Hosts = append(twoHosts.Spec.Hosts, "api.openai.com")
	dotted := apiRoute("not.a-label", "github-token")
	cases := []struct {
		route   workspaceapi.EgressRoute
		reason  string
		message string
	}{
		{apiRoute("github", "github-token"), workspaceapi.ReasonAccepted, "bound"},
		{apiRoute("no-secret", "absent"), workspaceapi.ReasonKeyMissing, "not in the gateway's namespace"},
		{apiRoute("no-key", "other-key"), workspaceapi.ReasonKeyMissing, "holds no key"},
		{apiRoute("bad-value", "line-break"), workspaceapi.ReasonKeyMissing, "a value the gateway does not take"},
		{both, workspaceapi.ReasonRejected, "both a secretRef and a connection, or neither"},
		{neither, workspaceapi.ReasonRejected, "both a secretRef and a connection, or neither"},
		{connection, workspaceapi.ReasonAccepted, "bound"},
		{twoHosts, workspaceapi.ReasonRejected, "other than one host"},
		{dotted, workspaceapi.ReasonRejected, "not a DNS label"},
	}
	routes := routeFixture()
	routes.items = nil
	names := []string{}
	for _, c := range cases {
		routes.items = append(routes.items, c.route)
		names = append(names, c.route.Name)
	}
	routes.secrets["sluice/other-key"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"token": []byte(githubToken)}}
	routes.secrets["sluice/line-break"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"key": []byte(githubToken + "\n")}}
	e, gw, policies := newRouteEgress(t, routes, testLog())
	policies.items[0].Spec.Routes = names
	require.NoError(t, e.sync(t.Context()))

	for _, c := range cases {
		cond := routes.ready(t, c.route.Name)
		assert.Equal(t, c.reason, cond.Reason, "%s: %s", c.route.Name, cond.Message)
		assert.Contains(t, cond.Message, c.message, c.route.Name)
		assert.Equal(t, c.reason == workspaceapi.ReasonAccepted, cond.Status == metav1.ConditionTrue, c.route.Name)
		assert.EqualValues(t, 1, cond.ObservedGeneration, c.route.Name)
	}
	require.Len(t, gw.table(t).Secrets, 1, "only the ready route is in the table")
	assert.Equal(t, "github", gw.table(t).Secrets[0].Name)
	assert.Len(t, gw.table(t).Workspaces[0].Bindings, 1)

	written := len(routes.written)
	require.NoError(t, e.sync(t.Context()))
	assert.Len(t, routes.written, written, "a condition that did not change is not written again")
}

// A Secret the cluster's administrator changes, or a tool such as External
// Secrets writes, reaches the gateway on the next pass, with no restart; an
// unchanged one is not sealed again, so the table stays as it was.
func TestEgress_SealsTheNewValueWhenARoutesSecretChanges(t *testing.T) {
	routes := routeFixture()
	e, gw, _ := newRouteEgress(t, routes, testLog())
	require.NoError(t, e.sync(t.Context()))
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 1, gw.sets, "an unchanged Secret is not sealed again")

	routes.secrets["sluice/anthropic-key"] = Secret{ResourceVersion: "2", Data: map[string][]byte{"key": []byte(anthropicKey + "-ROTATED")}}
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 2, gw.sets)
	llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
	require.True(t, ok)
	assert.Equal(t, egressapi.Value(anthropicKey+"-ROTATED"), llm.Value)

	delete(routes.secrets, "sluice/anthropic-key")
	require.NoError(t, e.sync(t.Context()))
	_, ok = gw.workspace(t, vmAddress).LLMBinding("anthropic")
	assert.False(t, ok, "a route whose Secret is gone is bound no more")
	assert.Equal(t, workspaceapi.ReasonKeyMissing, routes.ready(t, "anthropic").Reason)
}

// No credential, nor a part of one, reaches the node agent's log, a route's
// status or the gateway's table, whatever happens to the route. The control
// is that each was written: the log names the routes, the statuses were
// written, and the table binds the credential, sealed.
func TestEgress_PutsNoCredentialInItsLogStatusOrTable(t *testing.T) {
	var logged bytes.Buffer
	routes := routeFixture()
	routes.items = append(routes.items, apiRoute("bad-value", "line-break"))
	routes.secrets["sluice/line-break"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"key": []byte("ghp_test-credential-BROKEN\nLINE")}}
	e, gw, policies := newRouteEgress(t, routes, slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	policies.items[0].Spec.Routes = append(policies.items[0].Spec.Routes, "bad-value")
	require.NoError(t, e.sync(t.Context()))
	routes.secrets["sluice/anthropic-key"] = Secret{ResourceVersion: "2", Data: map[string][]byte{"key": []byte("not taken\x01CONTROL")}}
	require.NoError(t, e.sync(t.Context()))

	table, err := json.Marshal(gw.table(t))
	require.NoError(t, err)
	statuses := strings.Join(routes.written, "\n")
	require.Contains(t, logged.String(), `"route":"bad-value"`, "control: the log records the routes")
	require.Contains(t, statuses, workspaceapi.ReasonKeyMissing, "control: the statuses were written")
	require.Contains(t, string(table), `"sealed":"`, "control: the table carries a credential, sealed")
	for _, fragment := range []string{"ANTHROPIC", "GITHUB", "BROKEN", "CONTROL", "sk-ant", "ghp_"} {
		for what, text := range map[string]string{"log": logged.String(), "status": statuses, "table": string(table)} {
			assert.NotContains(t, text, fragment, "the %s holds a part of a credential", what)
		}
	}
}

// A gateway that answers no key gets the routes without a value, so it
// refuses their requests and still carries the workspace's hosts; the
// control is the same table with a key (above), whose binding has a value.
func TestEgress_BindsARouteWithNoValueWhenTheGatewayHoldsNoKey(t *testing.T) {
	e, gw, _ := newRouteEgress(t, routeFixture(), testLog())
	gw.key = nil
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Secrets, 2)
	assert.Empty(t, gw.table(t).Secrets[0].Sealed)
	llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
	require.True(t, ok)
	assert.Empty(t, llm.Value)
	assert.NotEmpty(t, llm.Lacks)
}

// A workspace whose policy's hosts and its routes' hosts are together more
// than the gateway takes binds no route, so the table stays one the gateway
// takes; the control is the same policy with room for the routes' hosts.
func TestEgress_BindsNoRouteWhenTheHostsWouldBeMoreThanTheGatewayTakes(t *testing.T) {
	for _, n := range []int{egressapi.MaxHosts - 2, egressapi.MaxHosts} {
		t.Run(fmt.Sprint(n, " hosts"), func(t *testing.T) {
			e, gw, policies := newRouteEgress(t, routeFixture(), testLog())
			hosts := make([]string, n)
			for i := range hosts {
				hosts[i] = fmt.Sprintf("host-%d.example.org", i)
			}
			policies.items[0].Spec.Hosts = hosts
			require.NoError(t, e.sync(t.Context()))
			w := gw.table(t).Workspaces[0]
			if n == egressapi.MaxHosts {
				assert.Empty(t, w.Bindings)
				assert.Len(t, w.Hosts, n)
				return
			}
			assert.Len(t, w.Bindings, 2)
			assert.Len(t, w.Hosts, n+2)
		})
	}
}

// fakeSandboxReader holds Sandboxes by namespace/name.
type fakeSandboxReader struct {
	items map[string]SandboxObject
	err   error
}

func (f *fakeSandboxReader) Sandbox(_ context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	if f.err != nil {
		return SandboxObject{}, f.err
	}
	o, ok := f.items[ref.Namespace+"/"+ref.Name]
	if !ok {
		return SandboxObject{}, ErrSandboxNotFound
	}
	return o, nil
}

func connectionRoute(name, connection string) workspaceapi.EgressRoute {
	r := apiRoute(name, "")
	r.Spec.SecretRef, r.Spec.Connection = nil, connection
	return r
}

// newBrokerEgress is a node agent whose Pod team-a/ws-1 is owned by the Sandbox ws-1 of uid
// sandbox-1, which carries principal when it is not empty, and whose policy web names the
// connection route github-app and the key route github.
func newBrokerEgress(t *testing.T, principal string) (*Egress, *fakeGateway, *fakeSandboxReader) {
	t.Helper()
	routes := routeFixture()
	routes.items = []workspaceapi.EgressRoute{apiRoute("github", "github-token"), connectionRoute("github-app", "github")}
	e, gw, policies, _ := newEgressWith(t, "web", routes, testLog())
	policies.items[0].Spec.Routes = []string{"github", "github-app"}
	pods := e.pods.(*fakePods)
	pod := pods.pods["team-a/ws-1"]
	pod.Owners = []metav1.OwnerReference{{APIVersion: "agents.x-k8s.io/v1beta1", Kind: "Sandbox", Name: "ws-1", UID: "sandbox-1"}}
	pods.pods["team-a/ws-1"] = pod
	obj := SandboxObject{UID: "sandbox-1", Annotations: map[string]string{}}
	if principal != "" {
		obj.Annotations[workspaceapi.AnnotationPrincipal] = principal
	}
	sandboxes := &fakeSandboxReader{items: map[string]SandboxObject{"team-a/ws-1": obj}}
	e.sandboxes = sandboxes
	return e, gw, sandboxes
}

func TestEgress_GivesTheGatewayTheSandboxAndPrincipalAndBindsAConnectionRouteWithNoValue(t *testing.T) {
	e, gw, _ := newBrokerEgress(t, "opaque principal")
	require.NoError(t, e.sync(t.Context()))
	ws := gw.table(t).Workspaces[0]
	assert.Equal(t, &egressapi.Sandbox{Namespace: "team-a", Name: "ws-1", UID: "sandbox-1"}, ws.Sandbox)
	assert.Equal(t, "opaque principal", ws.Principal, "the annotation as it is, with nothing read into it")

	var broker *egressapi.Secret
	for i, s := range gw.table(t).Secrets {
		if s.Provider == egressapi.ProviderBroker {
			broker = &gw.table(t).Secrets[i]
		}
	}
	require.NotNil(t, broker, "the connection route is a broker secret of the table")
	assert.Equal(t, "github", broker.Connection)
	assert.Empty(t, broker.Sealed, "no value")
	assert.Empty(t, broker.KeyID)
	assert.Equal(t, []string{"api.github.com"}, broker.Hosts)
	assert.Equal(t, "/repos/garamsh/", broker.PathPrefix)
	assert.Equal(t, egressapi.SecretRef{Caller: RouteCaller, Name: "github-app"}, broker.SecretRef)
	require.Len(t, ws.Bindings, 2, "the workspace binds the key route and the connection route")
	assert.Equal(t, workspaceapi.RoutePlaceholder("github-app"), ws.Bindings[1].Placeholder)
}

// A workspace the caller did not make as a Sandbox with a principal gets no broker secret; the
// key route beside it is bound as before, which is the control.
func TestEgress_BindsNoBrokerSecretForAPodWithoutASandboxOwnerOrAPrincipal(t *testing.T) {
	cases := map[string]func(*Egress, *fakeSandboxReader){
		"no owner": func(e *Egress, _ *fakeSandboxReader) {
			pods := e.pods.(*fakePods)
			pod := pods.pods["team-a/ws-1"]
			pod.Owners = nil
			pods.pods["team-a/ws-1"] = pod
		},
		"an owner that is no Sandbox": func(e *Egress, _ *fakeSandboxReader) {
			pods := e.pods.(*fakePods)
			pod := pods.pods["team-a/ws-1"]
			pod.Owners = []metav1.OwnerReference{{APIVersion: "apps/v1", Kind: "ReplicaSet", Name: "ws-1", UID: "sandbox-1"}}
			pods.pods["team-a/ws-1"] = pod
		},
		"a Sandbox the API server lacks": func(_ *Egress, sb *fakeSandboxReader) { sb.items = nil },
		"a Sandbox of another uid": func(_ *Egress, sb *fakeSandboxReader) {
			o := sb.items["team-a/ws-1"]
			o.UID = "recreated"
			sb.items["team-a/ws-1"] = o
		},
		"no principal": func(_ *Egress, sb *fakeSandboxReader) {
			delete(sb.items["team-a/ws-1"].Annotations, workspaceapi.AnnotationPrincipal)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e, gw, sandboxes := newBrokerEgress(t, "p")
			mutate(e, sandboxes)
			require.NoError(t, e.sync(t.Context()))
			ws := gw.table(t).Workspaces[0]
			assert.Nil(t, ws.Sandbox)
			assert.Empty(t, ws.Principal)
			for _, s := range gw.table(t).Secrets {
				assert.NotEqual(t, egressapi.ProviderBroker, s.Provider, "no broker secret is in the table")
			}
			require.Len(t, ws.Bindings, 1, "control: the key route is still bound")
			assert.Equal(t, workspaceapi.RoutePlaceholder("github"), ws.Bindings[0].Placeholder)
		})
	}
}

// A Sandbox that cannot be read is tried again, so a failure of the API server does not leave a
// workspace without its principal for good.
func TestEgress_ReadsASandboxAgainAfterTheAPIServerFailed(t *testing.T) {
	e, gw, sandboxes := newBrokerEgress(t, "p")
	sandboxes.err = errors.New("connection refused")
	require.NoError(t, e.sync(t.Context()))
	assert.Empty(t, gw.table(t).Workspaces, "a workspace whose Sandbox is not read is left out of the table")
	sandboxes.err = nil
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, "p", gw.table(t).Workspaces[0].Principal)
}

// A principal set on the Sandbox after its Pod's facts were read is seen once
// they are read again, factsResync later, and a broker secret is bound then.
// The setup checks that before that the facts are kept, the Sandbox not read
// again.
func TestEgress_SeesAPrincipalSetOnTheSandboxLater(t *testing.T) {
	e, gw, sandboxes := newBrokerEgress(t, "")
	clock := newTestClock()
	e.now = clock.now
	require.NoError(t, e.sync(t.Context()))
	require.Empty(t, gw.table(t).Workspaces[0].Principal, "the setup: no principal yet")

	sandboxes.items["team-a/ws-1"].Annotations[workspaceapi.AnnotationPrincipal] = "p"
	clock.advance(factsResync - time.Second)
	require.NoError(t, e.sync(t.Context()))
	require.Empty(t, gw.table(t).Workspaces[0].Principal, "the setup: the facts are kept until factsResync")

	clock.advance(time.Second)
	require.NoError(t, e.sync(t.Context()))
	ws := gw.table(t).Workspaces[0]
	assert.Equal(t, "p", ws.Principal)
	assert.Len(t, ws.Bindings, 2, "the connection route is bound now")
}

// pathRoute is an LLM route to a gateway that serves the model API below a path of its own.
func pathRoute() workspaceapi.EgressRoute {
	r := llmRoute("anthropic", "anthropic-key")
	r.Spec.LLM.BasePath, r.Spec.LLM.KeyHeader = "/api", egressapi.KeyHeaderAuthorization
	return r
}

func TestEgress_GivesTheGatewayARoutesBasePathAndKeyHeaderAndSealsEachChangeAgain(t *testing.T) {
	routes := routeFixture()
	routes.items[0] = pathRoute()
	e, gw, _ := newRouteEgress(t, routes, testLog())
	require.NoError(t, e.sync(t.Context()))

	check := func(basePath, keyHeader string, sets int) {
		t.Helper()
		assert.Equal(t, sets, gw.sets)
		llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
		require.True(t, ok)
		assert.Equal(t, basePath, llm.LLM.BasePath)
		assert.Equal(t, keyHeader, llm.LLM.KeyHeader)
		assert.Equal(t, egressapi.Value(anthropicKey), llm.Value, "the gateway opens the value, so the seal binds the fields it was set with")
	}
	check("/api", egressapi.KeyHeaderAuthorization, 1)

	routes.items[0].Spec.LLM.BasePath = "/api/v2"
	require.NoError(t, e.sync(t.Context()))
	check("/api/v2", egressapi.KeyHeaderAuthorization, 2)

	routes.items[0].Spec.LLM.KeyHeader = egressapi.KeyHeaderXAPIKey
	require.NoError(t, e.sync(t.Context()))
	check("/api/v2", egressapi.KeyHeaderXAPIKey, 3)
}

// A route that names neither setting is set and sealed as before them: neither its secret nor
// the info its seal binds names one. The control is the route that names both.
func TestRouteSecret_NamesNoBasePathOrKeyHeaderForARouteWithoutThem(t *testing.T) {
	encoded := func(r workspaceapi.EgressRoute) (secret, info string) {
		t.Helper()
		s, err := routeSecret(&r)
		require.NoError(t, err)
		b, err := json.Marshal(s)
		require.NoError(t, err)
		i, err := s.Fields().Info(sealed.ValueLabel)
		require.NoError(t, err)
		return string(b), string(i)
	}
	plainSecret, plainInfo := encoded(llmRoute("anthropic", "anthropic-key"))
	pathSecret, pathInfo := encoded(pathRoute())
	for _, field := range []string{"basePath", "keyHeader"} {
		assert.NotContains(t, plainSecret, field)
		assert.NotContains(t, plainInfo, field)
		assert.Contains(t, pathSecret, field, "control")
		assert.Contains(t, pathInfo, field, "control")
	}
}

// denyRoute is an LLM route whose requests may not have the model API reach elsewhere itself.
func denyRoute() workspaceapi.EgressRoute {
	r := llmRoute("anthropic", "anthropic-key")
	r.Spec.LLM.RemoteTools = egressapi.RemoteToolsDeny
	return r
}

func TestEgress_GivesTheGatewayARoutesRemoteToolsAndSealsEachChangeAgain(t *testing.T) {
	routes := routeFixture()
	routes.items[0] = denyRoute()
	e, gw, _ := newRouteEgress(t, routes, testLog())
	require.NoError(t, e.sync(t.Context()))

	check := func(remoteTools string, sets int) {
		t.Helper()
		assert.Equal(t, sets, gw.sets)
		llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
		require.True(t, ok)
		assert.Equal(t, remoteTools, llm.LLM.RemoteTools)
		assert.Equal(t, egressapi.Value(anthropicKey), llm.Value, "the gateway opens the value, so the seal binds the fields it was set with")
	}
	check(egressapi.RemoteToolsDeny, 1)

	routes.items[0].Spec.LLM.RemoteTools = egressapi.RemoteToolsAllow
	require.NoError(t, e.sync(t.Context()))
	check(egressapi.RemoteToolsAllow, 2)

	routes.items[0].Spec.LLM.RemoteTools = ""
	require.NoError(t, e.sync(t.Context()))
	check("", 3)
}

// A route that does not state remoteTools is set and sealed as before it: neither its secret nor
// the info its seal binds names it. The control is the route that states it.
func TestRouteSecret_NamesNoRemoteToolsForARouteWithoutIt(t *testing.T) {
	encoded := func(r workspaceapi.EgressRoute) (secret, info string) {
		t.Helper()
		s, err := routeSecret(&r)
		require.NoError(t, err)
		b, err := json.Marshal(s)
		require.NoError(t, err)
		i, err := s.Fields().Info(sealed.ValueLabel)
		require.NoError(t, err)
		return string(b), string(i)
	}
	plainSecret, plainInfo := encoded(llmRoute("anthropic", "anthropic-key"))
	denySecret, denyInfo := encoded(denyRoute())
	assert.NotContains(t, plainSecret, "remoteTools")
	assert.NotContains(t, plainInfo, "remoteTools")
	assert.Contains(t, denySecret, "remoteTools", "control")
	assert.Contains(t, denyInfo, "remoteTools", "control")
}
