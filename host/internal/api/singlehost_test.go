package api

import (
	"context"
	"crypto"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	hostegress "github.com/garamsh/mvmd/host/internal/egress"
	"github.com/garamsh/mvmd/host/internal/egress/egresstest"
	"github.com/garamsh/mvmd/host/internal/egresslimit"
	"github.com/garamsh/mvmd/host/internal/machines"
	"github.com/garamsh/mvmd/host/internal/mvmd"
	"github.com/garamsh/mvmd/host/internal/signer"
	"github.com/garamsh/mvmd/lib/egressapi"
	"github.com/garamsh/mvmd/lib/hostapi"
	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/machineapi/machineapitest"
	"github.com/garamsh/mvmd/lib/routeapi"
	"github.com/garamsh/mvmd/lib/sealed"
)

// The zone of the single host's stable names, and the domains outside it hostd's configuration
// grants garam, and garam and functions.
const (
	singleZone                   = "m.example.test"
	singleDomain, singleShared   = "apps.garam.example", "shared.garam.example"
	singleHostImage              = "registry.example.test/app@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	singleHostCPUs, singleHostGB = 256, 1024
)

// singleGateway is the host side of the in-memory mvmd's taps, hostd's --machine-gateway.
var singleGateway = netip.MustParseAddr("10.1.0.1")

// singleForbidden is the prefix the single-host Machine API of the tests forbids every Machine.
var singleForbidden = netip.MustParsePrefix("192.168.0.0/24")

// slowDelete holds each delete of a microVM for longer than a round trip of the Machine API, so a
// deleted Machine is read as deleting before it is gone.
type slowDelete struct{ *hostapi.Client }

func (d slowDelete) DeleteMicroVM(ctx context.Context, name string) error {
	time.Sleep(300 * time.Millisecond)
	return d.Client.DeleteMicroVM(ctx, name)
}

// listFails is the host as the Machine API reaches it, whose microVMs' list fails while fail is set,
// as a list mvmd does not answer does.
type listFails struct {
	slowDelete
	fail *atomic.Bool
}

func (l listFails) MicroVMs(ctx context.Context) ([]hostapi.MicroVM, error) {
	if l.fail.Load() {
		return nil, errors.New("mvmd does not answer the list")
	}
	return l.slowDelete.MicroVMs(ctx)
}

// singleHost is hostd in single-host mode over the in-memory mvmd: its host API in process, the
// signer on a unix socket, and the Machine API on a TLS listener.
type singleHost struct {
	t      *testing.T
	o      machines.Options
	served atomic.Pointer[http.Handler]
	stop   func()
}

// start serves the Machine API from the records o.File holds and runs its reconciler.
func (h *singleHost) start() {
	m, err := machines.New(h.o)
	require.NoError(h.t, err)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Go(func() { m.Run(ctx) })
	handler := m.Handler()
	h.served.Store(&handler)
	h.stop = func() { cancel(); wg.Wait() }
}

// givenSecrets is hostd's egress component, which records the names of the secrets it was last given,
// and fails each set while fail is set.
type givenSecrets struct {
	*hostegress.Gateway
	mu   sync.Mutex
	last []string
	fail atomic.Bool
}

func (g *givenSecrets) SetSecrets(ctx context.Context, secrets []egressapi.Secret) error {
	if g.fail.Load() {
		return errors.New("the egress gateway does not answer")
	}
	g.mu.Lock()
	g.last = g.last[:0]
	for _, s := range secrets {
		g.last = append(g.last, s.SecretRef.String())
	}
	g.mu.Unlock()
	return g.Gateway.SetSecrets(ctx, secrets)
}

func (g *givenSecrets) names() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.last)
}

func TestSingleHost_PassesTheMachineAPIConformanceScenarios(t *testing.T) {
	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	dir := t.TempDir()
	rt := newFake()
	rt.sessionLimit = 16 // the guest agent's bound on the commands it runs
	rt.info.CPUs, rt.info.MemoryBytes = singleHostCPUs, singleHostGB<<30
	hostFile := filepath.Join(dir, "host.json")
	require.NoError(t, os.WriteFile(hostFile, []byte(`{"region":"kr-seoul"}`), 0o600))
	// The host runs the egress gateway at its machine gateway, which a fake stands for (ADR 0081).
	fakeGateway := egresstest.Start(t)
	// The gateway holds one private key, which every secret's value is sealed to (naru ADR 0104).
	gatewayKey, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	fakeGateway.SetKeys([]egressapi.Key{{ID: sealed.KeyID(gatewayKey.PublicKey().Bytes()), PublicKey: gatewayKey.PublicKey().Bytes()}})
	gw, err := hostegress.New(hostegress.Config{
		Control: egressapi.NewClient(fakeGateway.Socket), Listen: singleGateway, File: filepath.Join(dir, "egress.json"), Log: log,
	})
	require.NoError(t, err)
	given := &givenSecrets{Gateway: gw}
	stops, err := egresslimit.OpenStops("")
	require.NoError(t, err)
	hostd := New(Deps{Runtime: rt, HostFile: hostFile, InitFile: filepath.Join(dir, "init.json"), Log: log, Metrics: prometheus.NewRegistry(), SingleHost: true,
		MachineGateway: singleGateway, Egress: gw, EgressStops: stops,
		Routes: &Routes{File: filepath.Join(dir, "routes.json"), GID: -1, RevisionFile: filepath.Join(dir, "revision")}})

	sock, sg := startSigner(t)
	auth, err := sg.s.Authorities()
	require.NoError(t, err)
	operators := x509.NewCertPool()
	operators.AddCert(mustParse(t, auth.Operator))
	revocations := &identity.RevocationList{Source: identity.SocketSource{Path: sock}, Key: ed25519.PublicKey(auth.RevocationKey), Log: log}

	failList := &atomic.Bool{}
	h := &singleHost{t: t, o: machines.Options{
		Zone: singleZone, File: filepath.Join(dir, "machines.json"), Host: listFails{slowDelete{hostd.Local()}, failList},
		Signer: machines.NewSignerSocket(sock), Revocations: revocations,
		AliasDomains: map[string][]string{"garam": {singleDomain, singleShared}, "functions": {singleShared}},
		Routes:       true, Gateway: singleGateway, Interval: time.Hour, Log: log,
		Forbidden: []netip.Prefix{singleForbidden}, Egress: given,
	}}
	h.start()
	t.Cleanup(func() { h.stop() })

	serving, roots := servingPair(t)
	conf := machines.TLSConfig(&tls.Config{Certificates: []tls.Certificate{serving}, ClientCAs: operators, ClientAuth: tls.RequireAndVerifyClientCert})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*h.served.Load()).ServeHTTP(w, r) })}
	go func() { _ = srv.Serve(tls.NewListener(ln, conf)) }()
	t.Cleanup(func() { _ = srv.Close() })
	base := "https://" + ln.Addr().String()

	client := func(pair *tls.Certificate) (*machineapi.Client, *http.Client) {
		c := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}
		if pair != nil {
			c.Certificates = []tls.Certificate{*pair}
		}
		hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: c}}
		cl, err := machineapi.New(base, hc)
		require.NoError(t, err)
		return cl, hc
	}
	// garam's certificate is in its last 30 days, so it renews.
	garamKey, garam := sg.caller(t, "garam", 20)
	_, functions := sg.caller(t, "functions", 0)
	_, operator := sg.operator(t, "alice")
	garamClient, garamHTTP := client(&garam)
	functionsClient, _ := client(&functions)
	operatorClient, _ := client(&operator)
	anonymous, _ := client(nil)

	// put seals value, and clientSecret, to the key the API answers, for the caller and the
	// secret's fields, and puts the secret as cl.
	put := func(t *testing.T, cl *machineapi.Client, caller, name string, r machineapi.SecretRequest, value, clientSecret string) {
		t.Helper()
		keys, err := cl.GatewayKeys(t.Context())
		require.NoError(t, err)
		require.Len(t, keys, 1, "the API answers the gateway's key")
		r, err = machineapi.SealSecret(keys[0], caller, name, r, []byte(value), []byte(clientSecret))
		require.NoError(t, err)
		_, _, err = cl.PutSecret(t.Context(), name, r)
		require.NoError(t, err)
	}
	// opened is the value, and the client secret, the gateway opens of the table's s: what hostd
	// passed it, unchanged, opens with the gateway's key and s's own fields, or is "".
	opened := func(s egressapi.Secret) (string, string) {
		if s.Sealed == "" {
			return "", ""
		}
		v, err := sealed.Open(gatewayKey, infoOf(t, s.Fields(), sealed.ValueLabel), s.Sealed)
		if err != nil {
			return "<does not open>", ""
		}
		cs := ""
		if s.OAuth != nil && s.OAuth.SealedClientSecret != "" {
			b, err := sealed.Open(gatewayKey, infoOf(t, s.Fields(), sealed.ClientSecretLabel), s.OAuth.SealedClientSecret)
			if err != nil {
				return string(v), "<does not open>"
			}
			cs = string(b)
		}
		return string(v), cs
	}
	value := func(s egressapi.Secret) string { v, _ := opened(s); return v }

	t.Run("Routes", func(t *testing.T) {
		m, _, err := garamClient.CreateMachine(t.Context(), "routed", singleSpec())
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			b, err := os.ReadFile(filepath.Join(dir, "routes.json"))
			var f routeapi.File
			if err != nil || json.Unmarshal(b, &f) != nil {
				return false
			}
			return slices.ContainsFunc(f.Routes, func(r routeapi.Route) bool {
				return r.Hostname == machineapi.StableName(m.ID, "", singleZone) && r.Running && r.Port == 8080
			})
		}, 10*time.Second, 20*time.Millisecond, "the proxy's routes name the running Machine's service")
	})

	// The gateway is given each Machine's hosts and bindings with its create, and the secrets a
	// Machine of the host binds, whole, before that create; a secret no Machine binds is not given,
	// and a replaced or deleted one reaches the gateway with no create (ADR 0081 items 6, 9 and 10).
	t.Run("Gateway", func(t *testing.T) {
		ctx := t.Context()
		plain, clientSecret := machineapitest.SecretMarker+"single-host", machineapitest.SecretMarker+"single-host-client"
		oauth := &machineapi.OAuthRefresh{TokenURL: "https://auth.example.com/token", ClientID: "client", ClientAuth: machineapi.ClientAuthBasic, Scope: "repo"}
		put(t, garamClient, "garam", "bound", machineapi.SecretRequest{
			Hosts: []string{"api.github.com"}, Body: true, Query: true, Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: oauth,
		}, plain, clientSecret)
		put(t, garamClient, "garam", "app", machineapi.SecretRequest{
			Hosts: []string{"api.github.com"}, Provider: machineapi.ProviderGitHubApp,
			GitHubApp: &machineapi.GitHubApp{AppID: 7, InstallationID: 9, API: "https://ghe.example.com/api/v3"},
		}, plain, "")
		put(t, garamClient, "garam", "unbound", machineapi.SecretRequest{Hosts: []string{"example.com"}}, machineapitest.SecretMarker+"unbound", "")

		spec := singleSpec()
		spec.GatewayHosts = []string{"api.github.com"}
		spec.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GH_TOKEN", Secret: "bound"}, {Placeholder: "GH_APP", Secret: "app"}}
		m, _, err := garamClient.CreateMachine(ctx, "gateway", spec)
		require.NoError(t, err)
		name := machineapi.MachinePrefix + m.ID + "-0"
		require.Eventually(t, func() bool {
			_, err := hostd.Local().MicroVM(ctx, name)
			return err == nil
		}, 10*time.Second, 20*time.Millisecond, "the reconciler made the Machine's microVM")

		secrets := func() map[string]egressapi.Secret {
			tb, _ := fakeGateway.Table()
			out := map[string]egressapi.Secret{}
			for _, s := range tb.Secrets {
				out[s.SecretRef.String()] = s
			}
			return out
		}
		tb, _ := fakeGateway.Table()
		i := slices.IndexFunc(tb.Workspaces, func(w egressapi.Workspace) bool { return w.ID == m.ID })
		require.GreaterOrEqual(t, i, 0, "the gateway holds the Machine's workspace under its id")
		assert.Equal(t, []string{"api.github.com"}, tb.Workspaces[i].Hosts)
		assert.ElementsMatch(t, []egressapi.Binding{
			{Placeholder: "GH_TOKEN", Secret: egressapi.SecretRef{Caller: "garam", Name: "bound"}},
			{Placeholder: "GH_APP", Secret: egressapi.SecretRef{Caller: "garam", Name: "app"}},
		}, tb.Workspaces[i].Bindings)
		got := secrets()["garam/bound"]
		require.NotNil(t, got.OAuth)
		assert.Equal(t, egressapi.Secret{
			SecretRef: egressapi.SecretRef{Caller: "garam", Name: "bound"}, Hosts: []string{"api.github.com"},
			Sealed: got.Sealed, KeyID: sealed.KeyID(gatewayKey.PublicKey().Bytes()),
			Body: true, Query: true, Provider: egressapi.ProviderOAuthRefresh,
			OAuth: &egressapi.OAuthRefresh{TokenURL: oauth.TokenURL, ClientID: "client", ClientAuth: egressapi.ClientAuthBasic, SealedClientSecret: got.OAuth.SealedClientSecret, Scope: "repo"},
		}, got, "every field of the secret, its sealed value and its client's sealed secret among them")
		v, cs := opened(got)
		assert.Equal(t, plain, v, "the sealed value reaches the gateway as the caller sealed it, and opens with its fields")
		assert.Equal(t, clientSecret, cs, "and so does the client's")
		assert.Equal(t, &egressapi.GitHubApp{AppID: 7, InstallationID: 9, API: "https://ghe.example.com/api/v3"}, secrets()["garam/app"].GitHubApp)
		assert.NotContains(t, secrets(), "garam/unbound", "a secret no Machine binds is not given")
		assert.ElementsMatch(t, []string{"garam/app", "garam/bound"}, given.names(), "nor held by hostd's egress component")
		rt.mu.Lock()
		files := rt.created[name].Files
		creates := slices.Index(rt.calls, "createMachine "+name)
		rt.mu.Unlock()
		assert.True(t, slices.ContainsFunc(files, func(f mvmd.File) bool { return f.Path == caPath }), "the Machine's CA is in its guest from its create")
		assert.GreaterOrEqual(t, creates, 0)

		changed := machineapitest.SecretMarker + "single-host-changed"
		put(t, garamClient, "garam", "bound", machineapi.SecretRequest{
			Hosts: []string{"api.github.com", "uploads.github.com"}, Provider: machineapi.ProviderOAuthRefresh, OAuthRefresh: oauth,
		}, changed, clientSecret)
		require.Eventually(t, func() bool {
			s := secrets()["garam/bound"]
			return value(s) == changed && len(s.Hosts) == 2
		}, 10*time.Second, 20*time.Millisecond, "a replaced value and hosts reach the gateway")

		require.NoError(t, garamClient.DeleteSecret(ctx, "app"))
		require.Eventually(t, func() bool {
			s, ok := secrets()["garam/app"]
			return ok && s.Sealed == ""
		}, 10*time.Second, 20*time.Millisecond, "a deleted secret's value leaves the gateway, which refuses the requests that need it")
		rt.mu.Lock()
		n := 0
		for _, c := range rt.calls {
			if c == "createMachine "+name {
				n++
			}
		}
		rt.mu.Unlock()
		assert.Equal(t, 1, n, "the Machine is not created again")

		// A binding names the Machine's caller's secret: another caller's Machine cannot bind it.
		_, _, err = functionsClient.CreateMachine(ctx, "borrow", spec)
		var ae *machineapi.Error
		require.ErrorAs(t, err, &ae)
		assert.Equal(t, machineapi.CodeSecretNotFound, ae.Code)
		// Another caller's secret of the same name is its own: its Machine binds it, and garam's is
		// left as it was.
		otherValue := machineapitest.SecretMarker + "single-host-functions"
		put(t, functionsClient, "functions", "bound", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, otherValue, "")
		borrow := singleSpec()
		borrow.GatewayHosts = []string{"api.github.com"}
		borrow.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GH_TOKEN", Secret: "bound"}}
		fm, _, err := functionsClient.CreateMachine(ctx, "borrow", borrow)
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			tb, _ := fakeGateway.Table()
			return slices.ContainsFunc(tb.Workspaces, func(w egressapi.Workspace) bool { return w.ID == fm.ID })
		}, 10*time.Second, 20*time.Millisecond, "the reconciler made the other caller's Machine")
		tb, _ = fakeGateway.Table()
		i = slices.IndexFunc(tb.Workspaces, func(w egressapi.Workspace) bool { return w.ID == fm.ID })
		assert.Equal(t, []egressapi.Binding{{Placeholder: "GH_TOKEN", Secret: egressapi.SecretRef{Caller: "functions", Name: "bound"}}}, tb.Workspaces[i].Bindings,
			"the other caller's Machine binds its caller's secret")
		assert.True(t, value(secrets()["functions/bound"]) == otherValue, "which holds its caller's value")
		assert.True(t, value(secrets()["garam/bound"]) == changed, "and garam's is left as it was")

		// The gateway's state file holds no value (ADR 0081 item 8).
		state, err := os.ReadFile(filepath.Join(dir, "egress.json"))
		require.NoError(t, err)
		assert.Contains(t, string(state), "garam/bound", "control: the state names the secrets")
		assert.False(t, strings.Contains(string(state), machineapitest.SecretMarker), "the gateway's state file holds a value")
		// Nor does the records file, which holds the sealed value hostd cannot open (naru ADR 0104
		// item 7), nor hostd's log.
		records, err := os.ReadFile(filepath.Join(dir, "machines.json"))
		require.NoError(t, err)
		assert.Contains(t, string(records), secrets()["garam/bound"].Sealed, "control: the records hold the sealed value")
		assert.False(t, strings.Contains(string(records), machineapitest.SecretMarker), "the records file holds a plaintext value")
		assert.False(t, strings.Contains(logs.String(), machineapitest.SecretMarker), "hostd's log holds a plaintext value")

		require.NoError(t, functionsClient.DeleteMachine(ctx, "borrow"))
		require.NoError(t, garamClient.DeleteMachine(ctx, "gateway"))
	})

	// A delete or a replacement of a secret reaches the gateway while mvmd's list fails, and a set
	// the gateway did not take is given again at the next pass, though the records did not change.
	t.Run("GatewayRevocation", func(t *testing.T) {
		ctx := t.Context()
		plain := machineapitest.SecretMarker + "revoked"
		put(t, garamClient, "garam", "revoked", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, plain, "")
		spec := singleSpec()
		spec.GatewayHosts = []string{"api.github.com"}
		spec.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GH_TOKEN", Secret: "revoked"}}
		_, _, err := garamClient.CreateMachine(ctx, "revoking", spec)
		require.NoError(t, err)
		held := func() string {
			tb, _ := fakeGateway.Table()
			for _, s := range tb.Secrets {
				if s.SecretRef.String() == "garam/revoked" {
					return value(s)
				}
			}
			return ""
		}
		require.Eventually(t, func() bool { return held() == plain }, 10*time.Second, 20*time.Millisecond, "the setup: the gateway holds the value")

		given.fail.Store(true)
		replaced := machineapitest.SecretMarker + "replaced"
		put(t, garamClient, "garam", "revoked", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, replaced, "")
		require.Never(t, func() bool { return held() != plain }, 300*time.Millisecond, 20*time.Millisecond, "the setup: the set failed")
		given.fail.Store(false)
		// A write that changes no set wakes a pass.
		put(t, garamClient, "garam", "unbound", machineapi.SecretRequest{Hosts: []string{"example.com"}}, machineapitest.SecretMarker+"unbound", "")
		require.Eventually(t, func() bool { return held() == replaced }, 10*time.Second, 20*time.Millisecond,
			"a set the gateway did not take is given again")

		failList.Store(true)
		t.Cleanup(func() { failList.Store(false) })
		require.NoError(t, garamClient.DeleteSecret(ctx, "revoked"))
		require.Eventually(t, func() bool { return held() == "" }, 10*time.Second, 20*time.Millisecond,
			"a deleted secret's value leaves the gateway while mvmd's list fails")
		failList.Store(false)
		require.NoError(t, garamClient.DeleteMachine(ctx, "revoking"))
	})

	// A Machine whose bound secret was deleted before its microVM was made waits for the secret,
	// with the reason in its status, and is made once its caller puts the secret again (#933).
	t.Run("GatewayDeletedBeforeTheCreate", func(t *testing.T) {
		ctx := t.Context()
		h.stop()
		put(t, garamClient, "garam", "early", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, machineapitest.SecretMarker+"early", "")
		spec := singleSpec()
		spec.GatewayHosts = []string{"api.github.com"}
		spec.SecretBindings = []machineapi.SecretBinding{{Placeholder: "GH_TOKEN", Secret: "early"}}
		m, _, err := garamClient.CreateMachine(ctx, "early", spec)
		require.NoError(t, err)
		require.NoError(t, garamClient.DeleteSecret(ctx, "early"))
		h.start()

		require.Eventually(t, func() bool {
			got, err := garamClient.Machine(ctx, "early")
			return err == nil && got.Status.Phase == machineapi.PhasePending && strings.Contains(got.Status.Reason, "the secret early")
		}, 10*time.Second, 20*time.Millisecond, "the Machine waits for its secret, and says so")
		name := machineapi.MachinePrefix + m.ID + "-0"
		rt.mu.Lock()
		asked := slices.Contains(rt.calls, "createMachine "+name)
		rt.mu.Unlock()
		assert.False(t, asked, "its microVM is not asked for")

		put(t, garamClient, "garam", "early", machineapi.SecretRequest{Hosts: []string{"api.github.com"}}, machineapitest.SecretMarker+"early", "")
		require.Eventually(t, func() bool {
			_, err := hostd.Local().MicroVM(ctx, name)
			return err == nil
		}, 10*time.Second, 20*time.Millisecond, "control: the Machine is made once the secret is put again")
		require.NoError(t, garamClient.DeleteMachine(ctx, "early"))
	})

	// Each service's port admits the gateway, from which the host's proxy dials, and nothing else
	// admits anything (ADR 0082).
	t.Run("Ingress", func(t *testing.T) {
		spec := singleSpec()
		spec.Services = append(spec.Services, machineapi.Service{Name: "ssh", Port: 2222, Protocol: machineapi.ServiceTCP})
		m, _, err := garamClient.CreateMachine(t.Context(), "ingress", spec)
		require.NoError(t, err)
		var vm hostapi.MicroVM
		require.Eventually(t, func() bool {
			vm, err = hostd.Local().MicroVM(t.Context(), machineapi.MachinePrefix+m.ID+"-0")
			return err == nil
		}, 10*time.Second, 20*time.Millisecond, "the reconciler made the Machine's microVM")
		gateway := singleGateway.String() + "/32"
		require.Equal(t, []hostapi.Rule{
			{Prefix: gateway, Protocol: "tcp", Ports: []hostapi.PortRange{{First: 8080, Last: 8080}}},
			{Prefix: gateway, Protocol: "tcp", Ports: []hostapi.PortRange{{First: 2222, Last: 2222}}},
		}, vm.NetworkPolicy.Ingress)
	})

	// A spec's egress limits reach the host's create, which keeps them with the microVM (ADR 0105).
	t.Run("EgressLimitsReachTheHost", func(t *testing.T) {
		spec := singleSpec()
		spec.EgressLimits = &machineapi.EgressLimits{BandwidthMbps: 5, Connections: 64}
		m, _, err := garamClient.CreateMachine(t.Context(), "limited", spec)
		require.NoError(t, err)
		microVM := machineapi.MachinePrefix + m.ID + "-0"
		require.Eventually(t, func() bool {
			_, err := hostd.Local().MicroVM(t.Context(), microVM)
			return err == nil
		}, 10*time.Second, 20*time.Millisecond, "the reconciler made the Machine's microVM")
		made, err := rt.InspectMachine(t.Context(), microVM)
		require.NoError(t, err)
		assert.Equal(t, `{"bandwidthMbps":5,"connections":64}`, made.Annotations[LimitsAnnotation])
		require.NoError(t, garamClient.DeleteMachine(t.Context(), "limited"))
	})

	// A Machine the host stopped for its egress stays stopped with the reason until its caller starts
	// it (ADR 0107).
	t.Run("HostStopIsKept", func(t *testing.T) {
		m, _, err := garamClient.CreateMachine(t.Context(), "stopped-by-host", singleSpec())
		require.NoError(t, err)
		microVM := machineapi.MachinePrefix + m.ID + "-0"
		require.Eventually(t, func() bool {
			vm, err := hostd.Local().MicroVM(t.Context(), microVM)
			return err == nil && vm.State == mvmd.StateRunning
		}, 10*time.Second, 20*time.Millisecond, "the reconciler started the Machine's microVM")
		made, err := rt.InspectMachine(t.Context(), microVM)
		require.NoError(t, err)
		assert.Equal(t, egresslimit.Owner{Caller: "garam", Machine: "stopped-by-host"}, MachineOwner(made), "the create names the Machine's owner")

		require.NoError(t, stops.Put(microVM, egresslimit.Stop{Reason: egresslimit.ReasonEgressLimit, Detail: "too many tries", At: time.Now()}))
		require.NoError(t, rt.StopMachine(t.Context(), microVM, 0))
		// The reconciler passes at its start; its interval here is an hour.
		h.stop()
		h.start()
		require.Eventually(t, func() bool {
			got, err := garamClient.Machine(t.Context(), "stopped-by-host")
			return err == nil && got.Status.StopReason == machineapi.StopEgressLimit
		}, 10*time.Second, 20*time.Millisecond, "the Machine API reports the host's stop")
		got, err := garamClient.Machine(t.Context(), "stopped-by-host")
		require.NoError(t, err)
		assert.Equal(t, machineapi.StateStopped, got.Spec.State, "its desired state is stopped")
		assert.Equal(t, machineapi.PhaseStopped, got.Status.Phase)
		assert.Contains(t, got.Status.Reason, "too many tries")
		h.stop()
		h.start()
		assert.Never(t, func() bool {
			vm, err := hostd.Local().MicroVM(t.Context(), microVM)
			return err == nil && vm.State == mvmd.StateRunning
		}, 500*time.Millisecond, 20*time.Millisecond, "the reconciler's next pass does not start it again")

		_, err = garamClient.StartMachine(t.Context(), "stopped-by-host")
		require.NoError(t, err)
		require.Eventually(t, func() bool {
			got, err := garamClient.Machine(t.Context(), "stopped-by-host")
			return err == nil && got.Status.Phase == machineapi.PhaseRunning && got.Status.StopReason == ""
		}, 10*time.Second, 20*time.Millisecond, "the caller's start runs it and clears the reason")
		require.NoError(t, garamClient.DeleteMachine(t.Context(), "stopped-by-host"))
	})

	// A caller-only service is routed with the signer's caller authority and revocation list, and is
	// left out while they cannot be read, as orch leaves it out (ADR 0082 item 4).
	t.Run("CallerOnlyRoutes", func(t *testing.T) {
		sg.caller(t, "gone", 0)
		revoked, err := sg.s.RevokeCaller(sg.signed(t, identity.ActionRevokeCaller, identity.CallerRevokeRequest{Name: "gone"}))
		require.NoError(t, err)
		require.NotEmpty(t, revoked.Serials, "setup: the signer revoked a certificate of the caller gone")
		spec := singleSpec()
		spec.Services = append(spec.Services, machineapi.Service{Name: "private", Port: 9090, Protocol: machineapi.ServiceHTTP, CallerOnly: true})
		m, _, err := garamClient.CreateMachine(t.Context(), "caller-only", spec)
		require.NoError(t, err)
		open, private := machineapi.StableName(m.ID, "", singleZone), machineapi.StableName(m.ID, "private", singleZone)
		// table is the routes file once it routes the Machine's open service and, when callerOnly,
		// its caller-only one.
		table := func(callerOnly bool) routeapi.File {
			var f routeapi.File
			require.Eventually(t, func() bool {
				b, err := os.ReadFile(filepath.Join(dir, "routes.json"))
				f = routeapi.File{}
				if err != nil || json.Unmarshal(b, &f) != nil {
					return false
				}
				has := func(name string) bool {
					return slices.ContainsFunc(f.Routes, func(r routeapi.Route) bool { return r.Hostname == name && r.Running })
				}
				return has(open) && has(private) == callerOnly
			}, 10*time.Second, 20*time.Millisecond, "the routes name the open service, and the caller-only one: %v", callerOnly)
			return f
		}

		f := table(true)
		i := slices.IndexFunc(f.Routes, func(r routeapi.Route) bool { return r.Hostname == private })
		require.Equal(t, "garam", f.Routes[i].Caller, "the caller-only route names the Machine's caller")
		require.NotNil(t, f.Callers, "the table carries the caller trust")
		assert.Equal(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: auth.Operator})), f.Callers.Authorities, "the authority is the signer's, which issues callers")
		for _, r := range revoked.Serials {
			assert.Contains(t, f.Callers.Serials, r.Serial, "the revoked serials are the signer's list's")
		}
		assert.Contains(t, f.Callers.Revoked, "gone", "the revoked callers are the signer's list's")

		// The control: the same records, with a signer whose authorities cannot be read.
		h.stop()
		signer := h.o.Signer
		h.o.Signer = noAuthorities{signer}
		h.start()
		f = table(false)
		assert.Nil(t, f.Callers, "a table without the caller trust carries none")
		h.stop()
		h.o.Signer = signer
		h.start()
		f = table(true)
		i = slices.IndexFunc(f.Routes, func(r routeapi.Route) bool { return r.Hostname == open })
		require.Empty(t, f.Routes[i].Caller, "control: a service that is not callerOnly is any client's")

		// --machine-caller-only makes every service its caller's alone, the open one too (ADR 0108).
		h.stop()
		h.o.CallerOnly = true
		h.start()
		require.Eventually(t, func() bool {
			b, err := os.ReadFile(filepath.Join(dir, "routes.json"))
			f = routeapi.File{}
			if err != nil || json.Unmarshal(b, &f) != nil {
				return false
			}
			i := slices.IndexFunc(f.Routes, func(r routeapi.Route) bool { return r.Hostname == open })
			return i >= 0 && f.Routes[i].Caller == "garam"
		}, 10*time.Second, 20*time.Millisecond, "the open service's route names the Machine's caller")
		assert.False(t, slices.ContainsFunc(f.Routes, func(r routeapi.Route) bool { return r.Caller == "" }), "no route is any client's")
		require.NotNil(t, f.Callers, "the table carries the caller trust its routes are checked against")
		h.stop()
		h.o.CallerOnly = false
		h.start()
	})

	machineapitest.Run(t, machineapitest.Config{
		Caller: garamClient, Other: functionsClient, OtherRole: operatorClient, Anonymous: anonymous,
		HTTP: garamHTTP, URL: base, Zone: singleZone, AliasDomain: singleDomain, SharedAliasDomain: singleShared,
		Forbidden:  singleForbidden,
		Spec:       singleSpec(),
		Timeout:    10 * time.Second,
		Token:      func(t *testing.T, name string) string { return sg.token(t, name) },
		CallerKey:  garamKey,
		CallerCert: garam.Leaf,
		// The log's age, as a restart from a records file whose log of garam's holds no event.
		ExpireLog: func(t *testing.T) {
			h.stop()
			b, err := os.ReadFile(h.o.File)
			require.NoError(t, err)
			var rec map[string]any
			require.NoError(t, json.Unmarshal(b, &rec))
			rec["logs"].(map[string]any)["garam"].(map[string]any)["events"] = []any{}
			b, err = json.Marshal(rec)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(h.o.File, b, 0o600))
			h.start()
		},
		// The link is planted in the guest of the Machine's microVM, m-<id>-0.
		Symlink: func(t *testing.T, machine, path, target string) {
			m, err := garamClient.Machine(t.Context(), machine)
			require.NoError(t, err)
			rt.symlink(machineapi.MachinePrefix+m.ID+"-0", path, target)
		},
		// The in-memory mvmd's "stall" writes its arguments and runs until a signal ends it.
		Stall: func(output string) []string { return []string{"stall", output} },
		Echo:  []string{"echo-stdin"},
		// The in-memory mvmd holds a session's output from the offset it is told.
		ForgetOutput: func(t *testing.T, _, id string) uint64 { return rt.forgetOutput("session-" + id) },
	})
	// No line hostd logged while the scenarios ran holds a secret's value (ADR 0081 item 6).
	assert.False(t, strings.Contains(logs.String(), machineapitest.SecretMarker), "a line hostd logged holds a secret's value")
}

// noAuthorities is the signer with its authorities out of reach.
type noAuthorities struct{ machines.Credentials }

func (noAuthorities) Authorities(context.Context) (identity.Authorities, error) {
	return identity.Authorities{}, errors.New("the signer cannot answer now")
}

// singleSpec is a spec the in-memory mvmd runs, with a volume and a service.
func singleSpec() machineapi.Spec {
	return machineapi.Spec{
		Image: singleHostImage, CPU: 1, MemoryBytes: 512 << 20, RootDiskBytes: 1 << 30,
		Volumes:  []machineapi.Volume{{Name: "data", SizeBytes: 1 << 30, MountPath: "/data"}},
		Services: []machineapi.Service{{Name: "web", Port: 8080, Protocol: machineapi.ServiceHTTP}},
		Env:      map[string]string{"TOKEN": "s3cret"},
	}
}

// testSigner is the host's signer, initialised, with root's identity.
type testSigner struct {
	s       *signer.Signer
	rootKey *ecdsa.PrivateKey
	root    *x509.Certificate
}

// startSigner opens and initialises a signer and serves it on a unix socket, whose path it returns.
func startSigner(t *testing.T) (string, *testSigner) {
	t.Helper()
	// A unix socket's path is bounded at 108 bytes, which a test's temporary directory may pass.
	short, err := os.MkdirTemp("", "sg")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	dir := filepath.Join(short, "signer")
	require.NoError(t, os.Mkdir(dir, 0o700))
	s, err := signer.Open(signer.Options{Dir: dir, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	rec, err := identity.GenerateRecovery()
	require.NoError(t, err)
	pub, err := rec.Public().MarshalPublic()
	require.NoError(t, err)
	parsed, err := identity.ParseRecoveryPublic(pub)
	require.NoError(t, err)
	key, csr := newCSR(t)
	issued, err := s.Init(signer.InitOptions{RecoveryPublic: parsed, RootCSR: csr})
	require.NoError(t, err)
	sock := filepath.Join(short, "s.sock")
	ln, err := net.Listen("unix", sock)
	require.NoError(t, err)
	srv := &http.Server{Handler: s.Handler()}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock, &testSigner{s: s, rootKey: key, root: mustParse(t, issued.Certificate)}
}

func newCSR(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "ignored"}}, key)
	require.NoError(t, err)
	return key, csr
}

func mustParse(t *testing.T, der []byte) *x509.Certificate {
	t.Helper()
	c, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return c
}

func (s *testSigner) signed(t *testing.T, action string, body any) []byte {
	t.Helper()
	b, err := identity.SignRequest(action, body, time.Now().Add(time.Minute), s.rootKey, s.root)
	require.NoError(t, err)
	return b
}

func pairOf(key *ecdsa.PrivateKey, der []byte, leaf *x509.Certificate) tls.Certificate {
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// caller has root issue a caller certificate valid days, or the longest when 0.
func (s *testSigner) caller(t *testing.T, name string, days int) (crypto.Signer, tls.Certificate) {
	t.Helper()
	key, csr := newCSR(t)
	issued, err := s.s.IssueCaller(s.signed(t, identity.ActionIssueCaller, identity.CallerRequest{Name: name, Days: days, CSR: csr}))
	require.NoError(t, err)
	return key, pairOf(key, issued.Certificate, mustParse(t, issued.Certificate))
}

func (s *testSigner) operator(t *testing.T, name string) (crypto.Signer, tls.Certificate) {
	t.Helper()
	key, csr := newCSR(t)
	issued, err := s.s.IssueOperator(s.signed(t, identity.ActionIssueOperator, identity.IssueRequest{Name: name, Role: identity.RoleOperator, CSR: csr}))
	require.NoError(t, err)
	return key, pairOf(key, issued.Certificate, mustParse(t, issued.Certificate))
}

func (s *testSigner) token(t *testing.T, name string) string {
	t.Helper()
	tok, err := s.s.IssueCallerToken(s.signed(t, identity.ActionIssueCallerToken, identity.CallerTokenRequest{Name: name}))
	require.NoError(t, err)
	return tok.Token
}

// servingPair is a serving certificate for 127.0.0.1 and the pool that trusts it.
func servingPair(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "hostd"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf := mustParse(t, der)
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return pairOf(key, der, leaf), pool
}

// infoOf returns f's info under label, failing t where f has none.
func infoOf(t *testing.T, f sealed.Fields, label string) []byte {
	t.Helper()
	info, err := f.Info(label)
	require.NoError(t, err)
	return info
}
