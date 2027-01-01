package node

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"encoding/json"
	"errors"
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

// fakeProviders holds the cluster's ModelProviders and the Secrets of the
// gateway's namespace, and keeps each status written, as JSON, in written.
type fakeProviders struct {
	items   []workspaceapi.ModelProvider
	secrets map[string]Secret
	written []string
}

func (f *fakeProviders) ModelProviders(context.Context) ([]workspaceapi.ModelProvider, error) {
	out := make([]workspaceapi.ModelProvider, len(f.items))
	for i := range f.items {
		f.items[i].DeepCopyInto(&out[i])
	}
	return out, nil
}

func (f *fakeProviders) Secret(_ context.Context, namespace, name string) (Secret, error) {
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

func (f *fakeProviders) SetModelProviderStatus(_ context.Context, p *workspaceapi.ModelProvider) error {
	b, err := json.Marshal(p.Status)
	if err != nil {
		return err
	}
	f.written = append(f.written, string(b))
	for i := range f.items {
		if f.items[i].Name == p.Name {
			f.items[i].Status = p.DeepCopy().Status
		}
	}
	return nil
}

// ready answers the Ready condition of the provider name.
func (f *fakeProviders) ready(t *testing.T, name string) metav1.Condition {
	t.Helper()
	for _, p := range f.items {
		if p.Name == name {
			c := meta.FindStatusCondition(p.Status.Conditions, workspaceapi.ConditionModelProviderReady)
			require.NotNil(t, c, "the provider %s has a Ready condition", name)
			return *c
		}
	}
	t.Fatalf("no provider %s", name)
	return metav1.Condition{}
}

// The keys of the tests. Each is a value the gateway takes.
const (
	anthropicKey = "sk-ant-api03-test-credential-ANTHROPIC"
	openAIKey    = "sk-proj-test-credential-OPENAI"
)

func anthropicProvider(name, secret string) workspaceapi.ModelProvider {
	return workspaceapi.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: workspaceapi.ModelProviderSpec{
			Provider: "anthropic", Host: "api.anthropic.com", AllowedModels: []string{"claude-opus-5-5"},
			SecretRef: workspaceapi.ModelProviderSecretRef{Name: secret, Key: "key"},
		},
	}
}

func openAIProvider(name, secret string) workspaceapi.ModelProvider {
	return workspaceapi.ModelProvider{
		ObjectMeta: metav1.ObjectMeta{Name: name, Generation: 1},
		Spec: workspaceapi.ModelProviderSpec{
			Provider: "openai", Host: "models.example.org:8443", AllowedModels: []string{"gpt-test"},
			SecretRef: workspaceapi.ModelProviderSecretRef{Name: secret, Key: "key"},
		},
	}
}

// providerFixture is the providers anthropic and openai, each with its Secret
// in the gateway's namespace, and unused, which no policy names; team-a/web
// names the first two and absent, which no provider is.
func providerFixture() *fakeProviders {
	return &fakeProviders{
		items: []workspaceapi.ModelProvider{anthropicProvider("anthropic", "anthropic-key"), openAIProvider("openai", "openai-key"), openAIProvider("unused", "openai-key")},
		secrets: map[string]Secret{
			"sluice/anthropic-key": {ResourceVersion: "1", Data: map[string][]byte{"key": []byte(anthropicKey)}},
			"sluice/openai-key":    {ResourceVersion: "1", Data: map[string][]byte{"key": []byte(openAIKey)}},
		},
	}
}

func newProviderEgress(t *testing.T, providers *fakeProviders, log *slog.Logger) (*Egress, *fakeGateway, *fakePolicies) {
	t.Helper()
	e, gw, policies, _ := newEgressWith(t, "web", providers, log)
	policies.items[0].Spec.Routes = []string{"anthropic", "openai", "absent"}
	return e, gw, policies
}

func TestEgress_BindsTheProvidersItsPolicyNamesWithTheirKeysSealedToTheGatewaysKey(t *testing.T) {
	e, gw, _ := newProviderEgress(t, providerFixture(), testLog())
	require.NoError(t, e.sync(t.Context()))

	table := gw.table(t)
	require.Len(t, table.Secrets, 2, "the providers the policy names and that exist; not unused, which no workspace binds")
	assert.Equal(t, egressapi.SecretRef{Caller: RouteCaller, Name: "anthropic"}, table.Secrets[0].SecretRef)
	assert.Equal(t, egressapi.SecretRef{Caller: RouteCaller, Name: "openai"}, table.Secrets[1].SecretRef)
	assert.Equal(t, []egressapi.Binding{
		{Placeholder: "{sandbox-route:anthropic}", Secret: table.Secrets[0].SecretRef},
		{Placeholder: "{sandbox-route:openai}", Secret: table.Secrets[1].SecretRef},
	}, table.Workspaces[0].Bindings)

	ws := gw.workspace(t, vmAddress)
	for name, key := range map[string]string{"anthropic": anthropicKey, "openai": openAIKey} {
		llm, ok := ws.LLMBinding(name)
		require.True(t, ok, "%s is an LLM binding", name)
		assert.Empty(t, llm.Lacks)
		assert.Equal(t, egressapi.Value(key), llm.Value, "the gateway opens the value from the provider's Secret")
	}
	assert.Empty(t, ws.Bindings, "no key is put in anywhere but at the LLM listener")
}

// A provider's host is not one the workspace may reach by itself: the model is
// reached at the gateway's LLM listener. The control is that both providers are
// bound.
func TestEgress_AddsNoProvidersHostToTheWorkspacesHosts(t *testing.T) {
	e, gw, _ := newProviderEgress(t, providerFixture(), testLog())
	require.NoError(t, e.sync(t.Context()))

	w := gw.table(t).Workspaces[0]
	require.Len(t, w.Bindings, 2, "control: the providers are bound")
	assert.Equal(t, []string{"example.org", "*.github.com", "example.org:80"}, w.Hosts, "the policy's hosts alone")
}

// The key is put in only for its provider's host and models. Each refusal has
// its control, the provider's own host or model.
func TestEgress_BindsAProvidersKeyOnlyForItsHostAndModels(t *testing.T) {
	e, gw, _ := newProviderEgress(t, providerFixture(), testLog())
	require.NoError(t, e.sync(t.Context()))
	llm, ok := gw.workspace(t, vmAddress).LLMBinding("openai")
	require.True(t, ok)

	assert.True(t, llm.Allows("models.example.org", 8443))
	assert.False(t, llm.Allows("models.example.org", 443), "another port of the host")
	assert.False(t, llm.Allows("api.anthropic.com", 443), "another provider's host")
	assert.True(t, llm.LLM.Allows("gpt-test"))
	assert.False(t, llm.LLM.Allows("claude-opus-5-5"), "a model the provider does not allow")
}

func TestEgress_WritesEachProvidersReadyConditionAndBindsOnlyTheReadyOnes(t *testing.T) {
	noRef := anthropicProvider("no-ref", "")
	wildcard := anthropicProvider("wildcard", "anthropic-key")
	wildcard.Spec.Host = "*.anthropic.com"
	cases := []struct {
		provider workspaceapi.ModelProvider
		reason   string
		message  string
	}{
		{anthropicProvider("anthropic", "anthropic-key"), workspaceapi.ReasonAccepted, "bound"},
		{anthropicProvider("no-secret", "absent"), workspaceapi.ReasonKeyMissing, "not in the gateway's namespace"},
		{anthropicProvider("no-key", "other-key"), workspaceapi.ReasonKeyMissing, "holds no key"},
		{anthropicProvider("bad-value", "line-break"), workspaceapi.ReasonRejected, "a value the gateway does not take"},
		{noRef, workspaceapi.ReasonRejected, "names no Secret or no key"},
		{wildcard, workspaceapi.ReasonRejected, "other than one host"},
		{anthropicProvider("not.a-label", "anthropic-key"), workspaceapi.ReasonRejected, "not a DNS label"},
	}
	providers := providerFixture()
	providers.items = nil
	names := []string{}
	for _, c := range cases {
		providers.items = append(providers.items, c.provider)
		names = append(names, c.provider.Name)
	}
	providers.secrets["sluice/other-key"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"token": []byte(anthropicKey)}}
	providers.secrets["sluice/line-break"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"key": []byte(anthropicKey + "\n")}}
	e, gw, policies := newProviderEgress(t, providers, testLog())
	policies.items[0].Spec.Routes = names
	require.NoError(t, e.sync(t.Context()))

	for _, c := range cases {
		cond := providers.ready(t, c.provider.Name)
		assert.Equal(t, c.reason, cond.Reason, "%s: %s", c.provider.Name, cond.Message)
		assert.Contains(t, cond.Message, c.message, c.provider.Name)
		assert.Equal(t, c.reason == workspaceapi.ReasonAccepted, cond.Status == metav1.ConditionTrue, c.provider.Name)
		assert.EqualValues(t, 1, cond.ObservedGeneration, c.provider.Name)
	}
	require.Len(t, gw.table(t).Secrets, 1, "only the ready provider is in the table")
	assert.Equal(t, "anthropic", gw.table(t).Secrets[0].Name)
	assert.Len(t, gw.table(t).Workspaces[0].Bindings, 1)

	written := len(providers.written)
	require.NoError(t, e.sync(t.Context()))
	assert.Len(t, providers.written, written, "a condition that did not change is not written again")
}

// A Secret the cluster's administrator changes, or a tool such as External
// Secrets writes, reaches the gateway on the next pass, with no restart; an
// unchanged one is not sealed again, so the table stays as it was.
func TestEgress_SealsTheNewKeyWhenAProvidersSecretChanges(t *testing.T) {
	providers := providerFixture()
	e, gw, _ := newProviderEgress(t, providers, testLog())
	require.NoError(t, e.sync(t.Context()))
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 1, gw.sets, "an unchanged Secret is not sealed again")

	providers.secrets["sluice/anthropic-key"] = Secret{ResourceVersion: "2", Data: map[string][]byte{"key": []byte(anthropicKey + "-ROTATED")}}
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, 2, gw.sets)
	llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
	require.True(t, ok)
	assert.Equal(t, egressapi.Value(anthropicKey+"-ROTATED"), llm.Value)

	delete(providers.secrets, "sluice/anthropic-key")
	require.NoError(t, e.sync(t.Context()))
	_, ok = gw.workspace(t, vmAddress).LLMBinding("anthropic")
	assert.False(t, ok, "a provider whose Secret is gone is bound no more")
	assert.Equal(t, workspaceapi.ReasonKeyMissing, providers.ready(t, "anthropic").Reason)
}

// No key, nor a part of one, reaches the node agent's log, a provider's status
// or the gateway's table, whatever happens to the provider. The control is that
// each was written: the log names the providers, the statuses were written, and
// the table binds the key, sealed.
func TestEgress_PutsNoKeyInItsLogStatusOrTable(t *testing.T) {
	var logged bytes.Buffer
	providers := providerFixture()
	providers.items = append(providers.items, anthropicProvider("bad-value", "line-break"))
	providers.secrets["sluice/line-break"] = Secret{ResourceVersion: "1", Data: map[string][]byte{"key": []byte("sk-ant-test-credential-BROKEN\nLINE")}}
	e, gw, policies := newProviderEgress(t, providers, slog.New(slog.NewJSONHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	policies.items[0].Spec.Routes = append(policies.items[0].Spec.Routes, "bad-value")
	require.NoError(t, e.sync(t.Context()))
	providers.secrets["sluice/anthropic-key"] = Secret{ResourceVersion: "2", Data: map[string][]byte{"key": []byte("not taken\x01CONTROL")}}
	require.NoError(t, e.sync(t.Context()))

	table, err := json.Marshal(gw.table(t))
	require.NoError(t, err)
	statuses := strings.Join(providers.written, "\n")
	require.Contains(t, logged.String(), `"provider":"bad-value"`, "control: the log records the providers")
	require.Contains(t, statuses, workspaceapi.ReasonRejected, "control: the statuses were written")
	require.Contains(t, string(table), `"sealed":"`, "control: the table carries a key, sealed")
	for _, fragment := range []string{"ANTHROPIC", "OPENAI", "BROKEN", "CONTROL", "sk-ant", "sk-proj"} {
		for what, text := range map[string]string{"log": logged.String(), "status": statuses, "table": string(table)} {
			assert.NotContains(t, text, fragment, "the %s holds a part of a key", what)
		}
	}
}

// A gateway that answers no key gets the providers without a value, so it
// refuses their requests; the control is the same table with a key (above),
// whose binding has a value.
func TestEgress_BindsAProviderWithNoValueWhenTheGatewayHoldsNoKey(t *testing.T) {
	e, gw, _ := newProviderEgress(t, providerFixture(), testLog())
	gw.key = nil
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Secrets, 2)
	assert.Empty(t, gw.table(t).Secrets[0].Sealed)
	llm, ok := gw.workspace(t, vmAddress).LLMBinding("anthropic")
	require.True(t, ok)
	assert.Empty(t, llm.Value)
	assert.NotEmpty(t, llm.Lacks)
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

// newIdentityEgress is a node agent whose Pod team-a/ws-1 is owned by the Sandbox
// ws-1 of uid sandbox-1, which carries principal when it is not empty.
func newIdentityEgress(t *testing.T, principal string) (*Egress, *fakeGateway, *fakeSandboxReader) {
	t.Helper()
	e, gw, _, _ := newEgress(t, "web")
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

func TestEgress_GivesTheGatewayTheSandboxAndPrincipal(t *testing.T) {
	e, gw, _ := newIdentityEgress(t, "opaque principal")
	require.NoError(t, e.sync(t.Context()))
	ws := gw.table(t).Workspaces[0]
	assert.Equal(t, &egressapi.Sandbox{Namespace: "team-a", Name: "ws-1", UID: "sandbox-1"}, ws.Sandbox)
	assert.Equal(t, "opaque principal", ws.Principal, "the annotation as it is, with nothing read into it")
}

// A workspace the caller did not make as a Sandbox with a principal is given to
// the gateway with neither; the control is the Sandbox with one (above).
func TestEgress_GivesNoIdentityForAPodWithoutASandboxOwnerOrAPrincipal(t *testing.T) {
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
			e, gw, sandboxes := newIdentityEgress(t, "p")
			mutate(e, sandboxes)
			require.NoError(t, e.sync(t.Context()))
			ws := gw.table(t).Workspaces[0]
			assert.Nil(t, ws.Sandbox)
			assert.Empty(t, ws.Principal)
		})
	}
}

// A Sandbox that cannot be read is tried again, so a failure of the API server does not leave a
// workspace without its principal for good.
func TestEgress_ReadsASandboxAgainAfterTheAPIServerFailed(t *testing.T) {
	e, gw, sandboxes := newIdentityEgress(t, "p")
	sandboxes.err = errors.New("connection refused")
	require.NoError(t, e.sync(t.Context()))
	require.Len(t, gw.table(t).Workspaces, 1, "a workspace that runs stays in the table")
	assert.Empty(t, gw.table(t).Workspaces[0].Hosts, "and is given nothing until it is read")
	sandboxes.err = nil
	require.NoError(t, e.sync(t.Context()))
	assert.Equal(t, "p", gw.table(t).Workspaces[0].Principal)
}

// A principal set on the Sandbox after its Pod's facts were read is seen once
// they are read again, factsResync later. The setup checks that before that the
// facts are kept, the Sandbox not read again.
func TestEgress_SeesAPrincipalSetOnTheSandboxLater(t *testing.T) {
	e, gw, sandboxes := newIdentityEgress(t, "")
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
	assert.Equal(t, "p", gw.table(t).Workspaces[0].Principal)
}

// pathProvider is a provider to a gateway that serves the model API below a path of its own.
func pathProvider() workspaceapi.ModelProvider {
	r := anthropicProvider("anthropic", "anthropic-key")
	r.Spec.BasePath, r.Spec.KeyHeader = "/api", egressapi.KeyHeaderAuthorization
	return r
}

func TestEgress_GivesTheGatewayAProvidersBasePathAndKeyHeaderAndSealsEachChangeAgain(t *testing.T) {
	providers := providerFixture()
	providers.items[0] = pathProvider()
	e, gw, _ := newProviderEgress(t, providers, testLog())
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

	providers.items[0].Spec.BasePath = "/api/v2"
	require.NoError(t, e.sync(t.Context()))
	check("/api/v2", egressapi.KeyHeaderAuthorization, 2)

	providers.items[0].Spec.KeyHeader = egressapi.KeyHeaderXAPIKey
	require.NoError(t, e.sync(t.Context()))
	check("/api/v2", egressapi.KeyHeaderXAPIKey, 3)
}

// A provider that names neither setting is set and sealed as before them: neither its secret nor
// the info its seal binds names one. The control is the provider that names both.
func TestProviderSecret_NamesNoBasePathOrKeyHeaderForARouteWithoutThem(t *testing.T) {
	encoded := func(r workspaceapi.ModelProvider) (secret, info string) {
		t.Helper()
		s, err := providerSecret(&r)
		require.NoError(t, err)
		b, err := json.Marshal(s)
		require.NoError(t, err)
		i, err := s.Fields().Info(sealed.ValueLabel)
		require.NoError(t, err)
		return string(b), string(i)
	}
	plainSecret, plainInfo := encoded(anthropicProvider("anthropic", "anthropic-key"))
	pathSecret, pathInfo := encoded(pathProvider())
	for _, field := range []string{"basePath", "keyHeader"} {
		assert.NotContains(t, plainSecret, field)
		assert.NotContains(t, plainInfo, field)
		assert.Contains(t, pathSecret, field, "control")
		assert.Contains(t, pathInfo, field, "control")
	}
}

// denyProvider is a provider whose requests may not have the model API reach elsewhere itself.
func denyProvider() workspaceapi.ModelProvider {
	r := anthropicProvider("anthropic", "anthropic-key")
	r.Spec.RemoteTools = egressapi.RemoteToolsDeny
	return r
}

func TestEgress_GivesTheGatewayAProvidersRemoteToolsAndSealsEachChangeAgain(t *testing.T) {
	providers := providerFixture()
	providers.items[0] = denyProvider()
	e, gw, _ := newProviderEgress(t, providers, testLog())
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

	providers.items[0].Spec.RemoteTools = egressapi.RemoteToolsAllow
	require.NoError(t, e.sync(t.Context()))
	check(egressapi.RemoteToolsAllow, 2)

	providers.items[0].Spec.RemoteTools = ""
	require.NoError(t, e.sync(t.Context()))
	check("", 3)
}

// A provider that does not state remoteTools is set and sealed as before it: neither its secret nor
// the info its seal binds names it. The control is the provider that states it.
func TestProviderSecret_NamesNoRemoteToolsForARouteWithoutIt(t *testing.T) {
	encoded := func(r workspaceapi.ModelProvider) (secret, info string) {
		t.Helper()
		s, err := providerSecret(&r)
		require.NoError(t, err)
		b, err := json.Marshal(s)
		require.NoError(t, err)
		i, err := s.Fields().Info(sealed.ValueLabel)
		require.NoError(t, err)
		return string(b), string(i)
	}
	plainSecret, plainInfo := encoded(anthropicProvider("anthropic", "anthropic-key"))
	denySecret, denyInfo := encoded(denyProvider())
	assert.NotContains(t, plainSecret, "remoteTools")
	assert.NotContains(t, plainInfo, "remoteTools")
	assert.Contains(t, denySecret, "remoteTools", "control")
	assert.Contains(t, denyInfo, "remoteTools", "control")
}

// The gateway takes an address in a secret's hosts; a ModelProvider does not.
func TestProviderSecret_RefusesAnAddressAsTheHost(t *testing.T) {
	p := anthropicProvider("a", "key")
	_, err := providerSecret(&p)
	require.NoError(t, err, "control")
	p.Spec.Host = "10.0.0.5:7443"
	_, err = providerSecret(&p)
	assert.ErrorContains(t, err, "is an address")
}

// A value sealed by sluice's module at v0.1.0-dev.16, before a secret named a header or anywhere
// (sluice ADR 0036), opens under the fields a provider's secret has now: one the gateway's table
// holds stays readable over the upgrade.
func TestProviderSecret_OpensAValueSealedBeforeTheUpgrade(t *testing.T) {
	const sealedBefore = "n+Ea3BiY/07Ylq2vxzD1mt7wN6DntZaLaRg4qt3CO2o0qiLe8yDxTWSwrTwJTX8y/lex95/4PXO7tv+bRciic4XWKno="
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i + 1)
	}
	key, err := ecdh.X25519().NewPrivateKey(raw)
	require.NoError(t, err)
	p := anthropicProvider("anthropic", "key")
	p.Spec.AllowedModels = []string{"claude-opus"}
	s, err := providerSecret(&p)
	require.NoError(t, err)
	info, err := s.Fields().Info(sealed.ValueLabel)
	require.NoError(t, err)

	opened, err := sealed.Open(key, info, sealedBefore)
	require.NoError(t, err)
	assert.Equal(t, "sk-ant-sealed-before", string(opened))
}
