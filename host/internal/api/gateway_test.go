package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hostegress "github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/egress/egresstest"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
)

// secretValue is the sealed value of the secret the tests bind, which no answer and no log may hold
// (naru ADR 0104 item 7), and testKeyID the key it is sealed to.
var (
	secretValue = sealedOf("sealed-ghp-MARKER-9d2e71")
	testKeyID   = strings.Repeat("ab", 32)
)

// sealedOf is a sealed value of the right form whose base64 holds text, which a test searches
// answers and logs for. The host checks the form only: it cannot open a sealed value.
func sealedOf(text string) string {
	return base64.StdEncoding.EncodeToString([]byte(text + strings.Repeat("-", 64)))
}

const proxyURL = "http://10.1.0.1:3128"

var gatewayRule = hostapi.Rule{Prefix: "10.1.0.1/32", Protocol: "tcp", Ports: []hostapi.PortRange{{First: 3128, Last: 3128}, {First: 8090, Last: 8090}}}

// giveSecret gives the host the secret alice/github, for api.github.com, as orch would.
func giveSecret(t *testing.T, e *env) {
	t.Helper()
	require.NoError(t, e.gateway.SetSecrets(context.Background(), []egressapi.Secret{{
		SecretRef: egressapi.SecretRef{Caller: "alice", Name: "github"}, Hosts: []string{"api.github.com"}, Sealed: secretValue, KeyID: testKeyID,
	}}))
}

func boundGateway() map[string]any {
	return map[string]any{
		"id": "ws-web", "hosts": []string{"api.github.com", "example.com"},
		"bindings": []map[string]any{{"placeholder": "GITHUB_TOKEN_PLACEHOLDER", "caller": "alice", "secret": "github"}},
	}
}

func boundBody() map[string]any {
	b := createBody()
	b["gateway"] = boundGateway()
	return b
}

// workspaces returns the workspaces the fake gateway holds, by id.
func workspaces(t *testing.T, e *env) map[string]egressapi.Workspace {
	t.Helper()
	tb, ok := e.egress.Table()
	out := map[string]egressapi.Workspace{}
	if !ok {
		return out
	}
	for _, w := range tb.Workspaces {
		out[w.ID] = w
	}
	return out
}

func errorBody(t *testing.T, b []byte) hostapi.ErrorBody {
	t.Helper()
	var out hostapi.ErrorBody
	require.NoError(t, json.Unmarshal(b, &out), string(b))
	return out
}

func TestCreate_AMachineOnNoNetworkIsAdmittedToTheGatewayAndNamesItItsProxy(t *testing.T) {
	e := start(t)
	body := createBody()
	body["env"] = map[string]string{"HTTPS_PROXY": "http://mine:8080", "no_proxy": "localhost"}
	body["networkPolicy"] = hostapi.Policy{Egress: []hostapi.Rule{{Prefix: "203.0.113.0/24", Protocol: "tcp"}}}
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, string(b))

	c := e.rt.created["web"]
	assert.Equal(t, []hostapi.Rule{{Prefix: "203.0.113.0/24", Protocol: "tcp"}, gatewayRule}, c.Policy.Egress, "the request's rule stays a direct exception, and the gateway's ports are added")
	assert.Equal(t, map[string]string{"HTTP_PROXY": proxyURL, "HTTPS_PROXY": "http://mine:8080", "http_proxy": proxyURL, "https_proxy": proxyURL,
		"NO_PROXY": "10.1.0.1", "no_proxy": "localhost"}, c.Env, "a variable the request sets is its own")
	assert.Empty(t, c.RequestedIPv4, "a Machine that binds nothing has the address mvmd chooses")
	assert.Empty(t, c.Files, "and no CA")
	assert.Empty(t, workspaces(t, e), "a request with no gateway gives the gateway no workspace, which forwards nothing for it")
}

func TestCreate_ANetworksMemberIsNotRoutedThroughTheGateway(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "PUT", "/v1/networks/a", hostapi.NetworkRequest{Prefix: "10.1.0.0/16"})
	require.Equal(t, 200, code, string(b))
	body := createBody()
	body["network"] = "a"
	body["gateway"] = map[string]any{"id": "ws-web"}
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 422, code, string(b))
	assert.Equal(t, []string{"gateway"}, errorBody(t, b).Fields, "a gateway is refused with a network")

	delete(body, "gateway")
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, "control: the member without a gateway: %s", b)
	assert.Empty(t, e.rt.created["web"].Policy.Egress, "a member is given no rule to the gateway")
	assert.NotContains(t, e.rt.created["web"].Env, "HTTP_PROXY")
}

func TestCreate_AHostWithNoMachineGatewayRefusesAMachineOnNoNetwork(t *testing.T) {
	e := startWith(t, netip.Addr{})
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", createBody())
	require.Equal(t, 501, code, string(b))
	assert.Contains(t, errorBody(t, b).Error, "--machine-gateway")
	assert.Empty(t, e.rt.created, "nothing is made")

	e = start(t)
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", createBody())
	assert.Equal(t, 201, code, "control: the same request on a host with a gateway: %s", b)
}

func TestCreate_AMalformedGatewayIsInvalid(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	for name, g := range map[string]map[string]any{
		"an id that is no DNS label": {"id": "Not_A_Label"},
		"a host that is an address":  {"id": "ws-web", "hosts": []string{"10.0.0.1"}},
		"an empty placeholder":       {"id": "ws-web", "bindings": []map[string]any{{"placeholder": "", "caller": "alice", "secret": "github"}}},
	} {
		body := createBody()
		body["gateway"] = g
		code, b := e.do(t, c, "POST", "/v1/microvms", body)
		require.Equal(t, 422, code, "%s: %s", name, b)
		assert.Equal(t, []string{"gateway"}, errorBody(t, b).Fields, name)
	}
	assert.Empty(t, e.rt.created)
	body := createBody()
	body["gateway"] = map[string]any{"id": "ws-web", "hosts": []string{"example.com"}}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 201, code, "control: a well-formed gateway: %s", b)
}

func TestCreate_AFileUnderTheCAsDirectoryIsInvalid(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	body := createBody()
	body["files"] = []hostapi.File{{Path: "/etc/mvm-egress/ca.pem", Mode: 0o644, Content: []byte("mine")}}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 422, code, string(b))
	assert.Equal(t, []string{"files[0]"}, errorBody(t, b).Fields)

	body["files"] = []hostapi.File{{Path: "/etc/mvm-egressor/ca.pem", Mode: 0o644, Content: []byte("mine")}}
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	assert.Equal(t, 201, code, "control: a path beside the directory: %s", b)
}

func TestCreate_AMachineThatBindsGetsItsCAAndAnAddressTheGatewayKnewFirst(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))

	c := e.rt.created["web"]
	assert.Equal(t, "10.1.0.2", c.RequestedIPv4, "the first free address of the prefix, the gateway's own aside")
	ws := workspaces(t, e)
	require.Contains(t, ws, "ws-web")
	assert.Equal(t, netip.MustParseAddr("10.1.0.2"), ws["ws-web"].Source, "the gateway knew the address the Machine was created at")
	assert.Equal(t, []string{"api.github.com", "example.com"}, ws["ws-web"].Hosts)

	files := map[string]hostapi.File{}
	for _, f := range c.Files {
		files[f.Path] = f
	}
	require.Contains(t, files, "/etc/mvm-egress/ca.pem")
	assert.Equal(t, egresstest.CA("ws-web"), string(files["/etc/mvm-egress/ca.pem"].Content))
	assert.Equal(t, uint32(0o644), files["/etc/mvm-egress/ca.pem"].Mode)
	require.Contains(t, files, "/etc/mvm-egress/ca-bundle.pem")
	assert.True(t, strings.HasPrefix(string(files["/etc/mvm-egress/ca-bundle.pem"].Content), egresstest.CA("ws-web")))
	for _, v := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		assert.Equal(t, "/etc/mvm-egress/ca-bundle.pem", c.Env[v], v)
	}
	assert.Equal(t, "/etc/mvm-egress/ca.pem", c.Env["NODE_EXTRA_CA_CERTS"])
	assert.Equal(t, proxyURL, c.Env["HTTPS_PROXY"])
	assert.NotContains(t, string(b), secretValue, "the answer holds no value")

	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	assert.Equal(t, 200, code, "a repeat matches the Machine with its CA: %s", b)
	assert.Len(t, e.rt.created, 1)
}

func TestCreate_TheBundleHoldsTheHostsRoots(t *testing.T) {
	roots := t.TempDir() + "/roots.pem"
	require.NoError(t, os.WriteFile(roots, []byte("HOST ROOTS\n"), 0o600))
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.HostRoots = roots })
	giveSecret(t, e)
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	for _, f := range e.rt.created["web"].Files {
		if f.Path == "/etc/mvm-egress/ca-bundle.pem" {
			assert.Equal(t, egresstest.CA("ws-web")+"\nHOST ROOTS\n", string(f.Content))
		}
		if f.Path == "/etc/mvm-egress/ca.pem" {
			assert.NotContains(t, string(f.Content), "HOST ROOTS", "the CA alone, for Node.js, which adds it to its own roots")
		}
	}
}

func TestCreate_ABindingOfASecretTheHostWasNotGivenIsRefused(t *testing.T) {
	e := start(t)
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 409, code, string(b))
	assert.Equal(t, hostapi.CodeGatewayRefused, errorBody(t, b).Code)
	assert.Empty(t, e.rt.created, "nothing is made")
	assert.Empty(t, workspaces(t, e))

	giveSecret(t, e)
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	assert.Equal(t, 201, code, "control: the same request once the host holds the secret: %s", b)
}

func TestCreate_AFailedCreateTakesTheWorkspaceOffTheGateway(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.rt.failAt["createMachine web"] = errors.New("mvmd failed")
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 502, code, string(b))
	assert.Contains(t, e.rt.calls, "createMachine web", "the setup: the create was tried, after the table was set")
	assert.Empty(t, workspaces(t, e), "the workspace is taken off again")
	assert.Empty(t, e.gateway.Sources())

	delete(e.rt.failAt, "createMachine web")
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, "control: %s", b)
	assert.Contains(t, workspaces(t, e), "ws-web")
}

func TestCreate_AnAddressMvmdRefusesIsReplacedByTheNextFreeOne(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.rt.unlisted = []string{"10.1.0.2", "10.1.0.3"}
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	assert.Equal(t, "10.1.0.4", e.rt.created["web"].RequestedIPv4)
	assert.Equal(t, netip.MustParseAddr("10.1.0.4"), workspaces(t, e)["ws-web"].Source, "the gateway holds the address the Machine has")
}

func TestCreate_AnAddressAMachineHoldsIsNotAskedFor(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.rt.machines["first"] = mvmd.Machine{ID: "first", State: mvmd.StateRunning, Addresses: []string{"10.1.0.2"}}
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	assert.Equal(t, "10.1.0.3", e.rt.created["web"].RequestedIPv4)
	n := 0
	for _, c := range e.rt.calls {
		if c == "createMachine web" {
			n++
		}
	}
	assert.Equal(t, 1, n, "mvmd is asked once, for an address no Machine it lists holds")
}

func TestCreate_AFullPrefixIsUnavailable(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.rt.info.MachinePrefixes = []string{"10.1.0.0/29"}
	e.rt.unlisted = []string{"10.1.0.2", "10.1.0.3", "10.1.0.4", "10.1.0.5", "10.1.0.6"}
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 503, code, string(b))
	assert.Contains(t, errorBody(t, b).Error, "no free address")
	assert.Empty(t, workspaces(t, e), "the workspace is taken off again")

	e.rt.unlisted = e.rt.unlisted[:4]
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, "control: one address left: %s", b)
	assert.Equal(t, "10.1.0.6", e.rt.created["web"].RequestedIPv4)
}

func TestCreate_AGatewayThatDoesNotAnswerMakesNothing(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.egress.Down(true)
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 503, code, string(b))
	assert.Empty(t, e.rt.created)

	body := createBody()
	body["gateway"] = map[string]any{"id": "ws-web", "hosts": []string{"example.com"}}
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", body)
	require.Equal(t, 503, code, "one that binds nothing is removed again: %s", b)
	assert.NotContains(t, e.rt.machines, "web")

	e.egress.Down(false)
	code, b = e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, "control: %s", b)
	assert.Equal(t, netip.MustParseAddr("10.1.0.5"), workspaces(t, e)["ws-web"].Source, "the workspace of one that binds nothing has the address mvmd chose")
}

func TestDelete_TakesTheWorkspaceOffTheGateway(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	require.Contains(t, workspaces(t, e), "ws-web", "the setup")

	e.egress.Refuse("no")
	code, b = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 409, code, "a gateway that refuses is the delete's failure, so that it is retried: %s", b)
	e.egress.Refuse("")
	code, b = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 404, code, "the retry finds the microVM gone: %s", b)
	assert.Empty(t, workspaces(t, e), "and takes the workspace off")
}

func TestCreate_AMachineWhoseAddressMvmdChoosesFindsNoWorkspaceARefusedDeleteLeft(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	e.egress.Refuse("no")
	code, b = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 409, code, string(b))
	require.Contains(t, workspaces(t, e), "ws-web", "the setup: the gateway still holds the deleted Machine's workspace")

	e.egress.Refuse("")
	body := createBody()
	body["name"] = "other"
	code, b = e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, string(b))
	assert.Empty(t, workspaces(t, e), "the table is set again before mvmd chooses an address the workspace may hold")
}

func TestResume_AMachineOnNoNetworkIsAdmittedToTheGatewayWithItsWorkspace(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
	require.Equal(t, 201, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms/web/snapshot", hostapi.SnapshotRequest{Name: "snap-1"})
	require.Equal(t, 201, code, string(b))

	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Network: "a", Gateway: &hostapi.Gateway{ID: "ws-web2"}})
	require.Equal(t, 422, code, "a gateway with a network: %s", b)
	assert.Equal(t, []string{"gateway"}, errorBody(t, b).Fields)

	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Gateway: &hostapi.Gateway{ID: "ws-web2", Hosts: []string{"example.com"}}})
	require.Equal(t, 201, code, string(b))
	assert.Equal(t, []hostapi.Rule{gatewayRule}, e.rt.machines["web2"].Policy.Egress)
	assert.Equal(t, netip.MustParseAddr("10.1.0.6"), workspaces(t, e)["ws-web2"].Source)
}

func TestResume_ABindingOfASecretTheHostWasNotGivenRemovesTheMicroVM(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
	require.Equal(t, 201, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms/web/snapshot", hostapi.SnapshotRequest{Name: "snap-1"})
	require.Equal(t, 201, code, string(b))
	g := &hostapi.Gateway{ID: "ws-web2", Hosts: []string{"api.github.com"}, Bindings: []hostapi.GatewayBinding{{Placeholder: "P", Caller: "alice", Secret: "github"}}}
	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Gateway: g})
	require.Equal(t, 409, code, string(b))
	assert.Equal(t, hostapi.CodeGatewayRefused, errorBody(t, b).Code)
	assert.NotContains(t, e.rt.machines, "web2", "the restored microVM is removed")

	giveSecret(t, e)
	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Gateway: g})
	assert.Equal(t, 201, code, "control: %s", b)
}

func TestResume_AMachineWhoseSnapshotHoldsAnotherCAIsGivenTheGatewaysOwn(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms/web/snapshot", hostapi.SnapshotRequest{Name: "snap-1"})
	require.Equal(t, 201, code, string(b))

	g := &hostapi.Gateway{ID: "ws-web2", Hosts: []string{"api.github.com"}, Bindings: []hostapi.GatewayBinding{{Placeholder: "P", Caller: "alice", Secret: "github"}}}
	// The restored guest holds the files of the Machine the snapshot was taken of.
	e.rt.guest["web2"] = map[string][]byte{"/etc/mvm-egress/ca.pem": []byte(egresstest.CA("ws-web")), "/etc/mvm-egress/ca-bundle.pem": []byte("old bundle")}
	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Gateway: g})
	require.Equal(t, 201, code, string(b))
	assert.Equal(t, egresstest.CA("ws-web2"), string(e.rt.guest["web2"]["/etc/mvm-egress/ca.pem"]))
	assert.True(t, strings.HasPrefix(string(e.rt.guest["web2"]["/etc/mvm-egress/ca-bundle.pem"]), egresstest.CA("ws-web2")))
}

func TestResume_AMachineWhoseSnapshotHoldsNoCAIsGivenNone(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
	require.Equal(t, 201, code, string(b))
	code, b = e.do(t, c, "POST", "/v1/microvms/web/snapshot", hostapi.SnapshotRequest{Name: "snap-1"})
	require.Equal(t, 201, code, string(b))
	g := &hostapi.Gateway{ID: "ws-web2", Hosts: []string{"api.github.com"}, Bindings: []hostapi.GatewayBinding{{Placeholder: "P", Caller: "alice", Secret: "github"}}}
	code, b = e.do(t, c, "POST", "/v1/snapshots/snap-1/resume", hostapi.ResumeRequest{Name: "web2", Gateway: g})
	require.Equal(t, 201, code, string(b))
	assert.Empty(t, e.rt.guest["web2"])
}

func TestHost_ReportsTheEgressGatewaysHealth(t *testing.T) {
	e := start(t)
	read := func() *hostapi.EgressStatus {
		code, b := e.do(t, e.as(t, ReaderOrganization), "GET", "/v1/host", nil)
		require.Equal(t, 200, code, string(b))
		var h hostapi.Host
		require.NoError(t, json.Unmarshal(b, &h))
		return h.Egress
	}
	require.NotNil(t, read())
	assert.False(t, read().Healthy, "not before a check")
	e.gateway.Check(context.Background())
	assert.True(t, read().Healthy)
	e.egress.Down(true)
	e.gateway.Check(context.Background())
	assert.False(t, read().Healthy)

	assert.Nil(t, func() *hostapi.EgressStatus {
		e := startWith(t, netip.Addr{})
		code, b := e.do(t, e.as(t, ReaderOrganization), "GET", "/v1/host", nil)
		require.Equal(t, 200, code, string(b))
		var h hostapi.Host
		require.NoError(t, json.Unmarshal(b, &h))
		return h.Egress
	}(), "a host with no gateway reports none")
}

func TestEgress_TheLogAndTheStateHoldNoSecretValue(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	tb, _ := e.egress.Table()
	require.Equal(t, secretValue, tb.Secrets[0].Sealed, "the setup: the gateway was given the sealed value")
	e.egress.Refuse("refused")
	code, _ = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 409, code)
	e.gateway.Check(context.Background())

	assert.NotEmpty(t, e.egressLog.String(), "control: the refusals were logged")
	assert.NotContains(t, e.egressLog.String(), secretValue)
	b, err := os.ReadFile(e.egressFile)
	require.NoError(t, err)
	state := string(b)
	assert.Contains(t, state, "ws-web", "control: the state holds the workspace")
	assert.NotContains(t, state, secretValue)
}

// holdGateway takes the gateway's lock, as a create choosing its address does, until release.
func holdGateway(t *testing.T, e *env) (release func()) {
	t.Helper()
	entered, rel := make(chan struct{}), make(chan struct{})
	go func() { _ = e.gateway.Serialise(func() error { close(entered); <-rel; return nil }) }()
	<-entered
	var once sync.Once
	release = func() { once.Do(func() { close(rel) }) }
	t.Cleanup(release)
	return release
}

// called reports whether the fake was called with the step name.
func called(e *env, name string) bool {
	e.rt.mu.Lock()
	defer e.rt.mu.Unlock()
	return slices.Contains(e.rt.calls, name)
}

type asyncAnswer struct {
	code int
	body []byte
}

// doAsync is do in its own goroutine, whose answer the channel receives.
func (e *env) doAsync(t *testing.T, method, path string, body any) <-chan asyncAnswer {
	c := e.as(t, ProvisionerOrganization)
	out := make(chan asyncAnswer, 1)
	go func() {
		code, b := e.do(t, c, method, path, body)
		out <- asyncAnswer{code, b}
	}()
	return out
}

func TestCreate_EveryAddressMvmdChoosesIsChosenUnderTheGatewaysLock(t *testing.T) {
	for _, tc := range []struct {
		name, path, step, before string
		body                     any
		setup                    func(t *testing.T, e *env)
	}{
		{name: "a Machine that binds nothing", path: "/v1/microvms", body: createBody(), step: "createMachine web", before: "createDisk web.data"},
		{name: "an OS form", path: "/v1/microvms", body: osBody(), step: "createMachine web", before: "createRawDisk web.data"},
		{
			name: "a resume", path: "/v1/snapshots/snap-1/resume", body: hostapi.ResumeRequest{Name: "web2"}, step: "restore web2",
			setup: func(t *testing.T, e *env) {
				c := e.as(t, ProvisionerOrganization)
				code, b := e.do(t, c, "POST", "/v1/microvms", createBody())
				require.Equal(t, 201, code, string(b))
				code, b = e.do(t, c, "POST", "/v1/microvms/web/snapshot", hostapi.SnapshotRequest{Name: "snap-1"})
				require.Equal(t, 201, code, string(b))
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := start(t)
			if tc.setup != nil {
				tc.setup(t, e)
			}
			release := holdGateway(t, e)
			got := e.doAsync(t, "POST", tc.path, tc.body)
			if tc.before != "" {
				require.Eventually(t, func() bool { return called(e, tc.before) }, 5*time.Second, 5*time.Millisecond,
					"the disks are made before the lock, which is held only around mvmd's choice")
			}
			require.Never(t, func() bool { return called(e, tc.step) }, 300*time.Millisecond, 5*time.Millisecond,
				"mvmd is not asked for an address while another create holds the lock")
			release()
			a := <-got
			require.Equal(t, 201, a.code, string(a.body))
			assert.True(t, called(e, tc.step))
		})
	}
}

func TestCreate_AMachineGivenTheAddressOfOneRemovedOutsideHostdDoesNotInheritItsWorkspace(t *testing.T) {
	e := start(t)
	c := e.as(t, ProvisionerOrganization)
	body := createBody()
	body["gateway"] = map[string]any{"id": "ws-web", "hosts": []string{"example.com"}}
	code, b := e.do(t, c, "POST", "/v1/microvms", body)
	require.Equal(t, 201, code, string(b))
	require.Equal(t, netip.MustParseAddr("10.1.0.5"), workspaces(t, e)["ws-web"].Source, "the setup: the gateway forwards example.com for 10.1.0.5")

	// mvmctl deletes web, and mvmd gives its address to the next Machine.
	e.rt.mu.Lock()
	delete(e.rt.machines, "web")
	e.rt.mu.Unlock()
	other := createBody()
	other["name"] = "other"
	code, b = e.do(t, c, "POST", "/v1/microvms", other)
	require.Equal(t, 201, code, string(b))
	require.Equal(t, []string{"10.1.0.5"}, e.rt.machines["other"].Addresses)
	assert.Empty(t, workspaces(t, e), "the Machine that binds nothing reaches nothing through web's workspace")
	_, held := e.gateway.Workspace("web")
	assert.False(t, held)
}

func TestCreate_AConcurrentIdenticalBoundCreateLeavesTheWinnersWorkspace(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	release := holdGateway(t, e)
	got := e.doAsync(t, "POST", "/v1/microvms", boundBody())
	require.Eventually(t, func() bool { return called(e, "createDisk web.data") }, 5*time.Second, 5*time.Millisecond,
		"the setup: the request found no microVM web and waits for the lock")

	// The winner, which took the lock first, made web at 10.1.0.9 with its workspace.
	winner := hostegress.Workspace{
		ID: "ws-web", Source: netip.MustParseAddr("10.1.0.9"), Hosts: []string{"api.github.com", "example.com"},
		Bindings: []egressapi.Binding{{Placeholder: "GITHUB_TOKEN_PLACEHOLDER", Secret: egressapi.SecretRef{Caller: "alice", Name: "github"}}},
	}
	require.NoError(t, e.gateway.Put(context.Background(), "web", winner))
	e.rt.mu.Lock()
	e.rt.machines["web"] = mvmd.Machine{ID: "web", State: mvmd.StateRunning, Addresses: []string{"10.1.0.9"}}
	e.rt.mu.Unlock()
	release()

	a := <-got
	require.Equal(t, 409, a.code, string(a.body))
	held, ok := e.gateway.Workspace("web")
	require.True(t, ok, "the winner's workspace stays")
	assert.Equal(t, winner, held)
	assert.Equal(t, netip.MustParseAddr("10.1.0.9"), workspaces(t, e)["ws-web"].Source, "the gateway forwards for the winner's address")
	assert.False(t, called(e, "createMachine web"), "the loser asked mvmd for no Machine")
}

func TestCreate_ARepeatWithAnotherGatewayIsAConflict(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	before := workspaces(t, e)

	for name, change := range map[string]func(g map[string]any){
		"another host": func(g map[string]any) { g["hosts"] = []string{"api.github.com", "evil.example"} },
		"another binding": func(g map[string]any) {
			g["bindings"] = append(g["bindings"].([]map[string]any), map[string]any{"placeholder": "P2", "caller": "alice", "secret": "github"})
		},
		"another id": func(g map[string]any) { g["id"] = "ws-other" },
	} {
		body := boundBody()
		change(body["gateway"].(map[string]any))
		code, b = e.do(t, c, "POST", "/v1/microvms", body)
		assert.Equal(t, 409, code, "%s: %s", name, b)
	}
	none := createBody()
	code, b = e.do(t, c, "POST", "/v1/microvms", none)
	assert.Equal(t, 409, code, "no gateway: %s", b)
	assert.Equal(t, before, workspaces(t, e), "the gateway forwards no more than the create gave")
	assert.Len(t, e.rt.created, 1)

	code, b = e.do(t, c, "POST", "/v1/microvms", boundBody())
	assert.Equal(t, 200, code, "control: the same gateway: %s", b)
}

func TestCreate_ARepeatAfterTheHostsRootsChangedMatches(t *testing.T) {
	roots := t.TempDir() + "/roots.pem"
	require.NoError(t, os.WriteFile(roots, []byte("HOST ROOTS\n"), 0o600))
	e := startEnvRevoking(t, netip.MustParseAddr("10.1.0.1"), true, nil, func(d *Deps) { d.HostRoots = roots })
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))

	require.NoError(t, os.WriteFile(roots, []byte("HOST ROOTS\nANOTHER ROOT\n"), 0o600))
	code, b = e.do(t, c, "POST", "/v1/microvms", boundBody())
	assert.Equal(t, 200, code, "the host's roots are not the request's: %s", b)
}

func TestCreate_ABoundCreateWhoseStartFailedIsRepeatable(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	e.rt.failAt["start web"] = errors.New("boom")
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 502, code, string(b))
	require.Contains(t, e.rt.machines, "web", "the setup: the Machine was made")
	assert.Contains(t, workspaces(t, e), "ws-web", "the Machine made keeps its workspace")

	delete(e.rt.failAt, "start web")
	code, b = e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 200, code, "the repeat starts it: %s", b)
	assert.Equal(t, mvmd.StateRunning, e.rt.machines["web"].State)
	assert.Contains(t, workspaces(t, e), "ws-web")
}

// otherCreate is an identical create of web by another request as it runs under the gateway's lock:
// it puts web's workspace at 10.1.0.9 and mvmd makes web there. It runs the first time at answers
// true for a call of the fake, which waits for it at most 300 ms, as long as a request that holds
// the lock keeps it waiting; done is closed once it ran.
func otherCreate(t *testing.T, e *env, at func(call string) bool) (ws hostegress.Workspace, done <-chan struct{}) {
	t.Helper()
	ws = hostegress.Workspace{
		ID: "ws-web", Source: netip.MustParseAddr("10.1.0.9"), Hosts: []string{"api.github.com", "example.com"},
		Bindings: []egressapi.Binding{{Placeholder: "GITHUB_TOKEN_PLACEHOLDER", Secret: egressapi.SecretRef{Caller: "alice", Name: "github"}}},
	}
	ran := make(chan struct{})
	var once sync.Once
	e.rt.mu.Lock()
	e.rt.after = func(call string) {
		if !at(call) {
			return
		}
		once.Do(func() {
			go func() {
				defer close(ran)
				assert.NoError(t, e.gateway.Serialise(func() error {
					if err := e.gateway.Put(context.Background(), "web", ws); err != nil {
						return err
					}
					e.rt.mu.Lock()
					defer e.rt.mu.Unlock()
					e.rt.machines["web"] = mvmd.Machine{ID: "web", State: mvmd.StateRunning, Addresses: []string{"10.1.0.9"}}
					return nil
				}))
			}()
			select {
			case <-ran:
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
	e.rt.mu.Unlock()
	return ws, ran
}

func TestCreate_AFailedCreateLeavesTheWorkspaceOfACreateThatTookTheLockSince(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	e.rt.failAt["createMachine web"] = errors.New("mvmd failed")
	// The other request takes the lock once this one has found no Machine web to keep its
	// workspace for.
	ws, done := otherCreate(t, e, func(call string) bool { return call == "inspect web" && called(e, "createMachine web") })
	code, b := e.do(t, e.as(t, ProvisionerOrganization), "POST", "/v1/microvms", boundBody())
	require.Equal(t, 502, code, string(b))
	<-done

	held, ok := e.gateway.Workspace("web")
	require.True(t, ok, "the other request's workspace stays, so its Machine reaches the gateway and a repeat of it matches")
	assert.Equal(t, ws, held)
	assert.Equal(t, netip.MustParseAddr("10.1.0.9"), workspaces(t, e)["ws-web"].Source)
}

func TestDelete_LeavesTheWorkspaceOfACreateThatTookTheLockSince(t *testing.T) {
	e := start(t)
	giveSecret(t, e)
	c := e.as(t, ProvisionerOrganization)
	code, b := e.do(t, c, "POST", "/v1/microvms", boundBody())
	require.Equal(t, 201, code, string(b))
	// The other request makes web again once mvmd deleted it.
	ws, done := otherCreate(t, e, func(call string) bool { return call == "deleteMachine web" })
	code, b = e.do(t, c, "DELETE", "/v1/microvms/web", nil)
	require.Equal(t, 204, code, string(b))
	<-done

	held, ok := e.gateway.Workspace("web")
	require.True(t, ok, "the workspace of the Machine made again stays")
	assert.Equal(t, ws, held)
}
