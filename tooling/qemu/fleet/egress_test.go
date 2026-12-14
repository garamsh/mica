//go:build qemu_real

package fleet_test

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/machineapi"
	"github.com/garamsh/mvmd/lib/sealed"
	"github.com/garamsh/mvmd/tooling/qemu/internal/distro"
)

// The egress scenarios (#945, ADR 0081, ADR 0083): a Machine of the clients image runs curl and git
// as Debian ships them, through the proxy variables and the CA hostd puts in its environment, and
// reaches an HTTPS destination of its own through its host's egress gateway, which puts the caller's
// secret in place of the placeholder. One scenario runs on a single host (`mvmctl setup
// single-host`), the other on an orch fleet, where orch gives the host the secret.
//
// The destination is naru-httpsecho on the control host, at echoAddr, outside the management prefix
// that no Machine reaches directly; the Machines' host routes echoPrefix to it over the fleet NIC,
// resolves the names of egressDomain to it in /etc/hosts, and trusts the test CA that signs its
// certificate, installed before the gateway starts, as an operator adds a private CA.
const (
	egressDomain = "naru945.example"
	// echoHost is the host the secret token is allowed for, otherHost the one other-token is, and
	// tunnelHost one the Machine's list names with no secret; unlistedHost is on no list.
	// peerHost is on the list with the probe's port and resolves to another Machine of the host.
	echoHost     = "echo." + egressDomain
	otherHost    = "other." + egressDomain
	tunnelHost   = "plain." + egressDomain
	unlistedHost = "unlisted." + egressDomain
	peerHost     = "peer." + egressDomain
	// llmHost is the model API the llm secret is for, which naru-httpsecho answers as an
	// OpenAI-shaped one (ADR 0111).
	llmHost    = "llm." + egressDomain
	echoPrefix = "10.79.2.0/24"
	echoAddr   = "10.79.2.1"
	echoUnit   = "naru-httpsecho"
	echoCADir  = "/usr/local/share/ca-certificates"
	echoEtc    = "/etc/naru945"
	// egressCaller is the caller of both scenarios, and egressMachine the Machine that binds the
	// secrets.
	egressCaller  = machineCaller
	egressMachine = "ws-egress"
	// tokenSecret and otherSecret are the caller's secrets, bound by the placeholders.
	tokenSecret, otherSecret           = "token", "other-token"
	tokenPlaceholder, otherPlaceholder = "naru945-token-placeholder", "naru945-other-placeholder"
	// llmSecret is the caller's llm secret, llmPlaceholder the token the Machine sends in place of
	// its key, and llmModel the one model it allows.
	llmSecret, llmPlaceholder, llmModel = "llm", "naru945-llm-placeholder", "naru945-model"
	// llmPort is the gateway's LLM listener's port, lib/wire.LLMPort.
	llmPort = "8090"
	// repoPath is the repository git lists, and repoHead the commit naru-httpsecho advertises.
	repoPath = "/naru945.git"
	repoHead = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
	// egressPort is the gateway's port, lib/wire.EgressPort.
	egressPort = "3128"
	// gatewayFromNoMachine is the comment of the input chain's rule that drops a packet to the
	// gateway's port from anything but a Machine, as naru-nftprobe prints it.
	gatewayFromNoMachine = "the_gateway_from_no_Machine"
)

// egressScenario is a host that runs Machines through its egress gateway and the caller's Machine API.
type egressScenario struct {
	*fleet
	host int
	api  *machineapi.Client
	// token, other and llmKey are the secrets' values: random, so that no journal holds them by
	// chance.
	token, other, llmKey string
	// keyID is the gateway key's ID, whose private half placeGatewayKey put on the host and whose
	// public half the Machine API publishes (ADR 0104).
	keyID string
}

// gatewayKeyDir is mvm-egress's key directory, gateway.DefaultKeyDir, where the operator puts the
// private half of each gateway key.
const gatewayKeyDir = "/var/lib/mvm-egress/keys"

// placeGatewayKey makes a gateway key, puts its private half on the host as the operator does
// (docs/operations/egress-gateway.md), mode 0600 and owned by mvm-egress, and returns its public
// half, PEM as openssl pkey -pubout writes it.
func (e *egressScenario) placeGatewayKey() string {
	t := e.t
	k, err := ecdh.X25519().GenerateKey(rand.Reader)
	require.NoError(t, err)
	priv, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	pub, err := x509.MarshalPKIXPublicKey(k.PublicKey())
	require.NoError(t, err)
	e.keyID = sealed.KeyID(k.PublicKey().Bytes())
	e.sh(e.host, "install -d -m 0700 -o mvm-egress -g mvm-egress "+gatewayKeyDir)
	e.put(e.host, gatewayKeyDir+"/"+e.keyID[:16]+".pem", 0o600, "mvm-egress:mvm-egress", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: priv})))
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))
}

func TestFleet_AMachineReachesItsHostsThroughTheEgressGatewayWithItsSecretsOnASingleHost(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 1, hosts: 1, vmMiB: 1024})
	host := f.hosts()[0]
	f.startEcho(host)
	e := &egressScenario{fleet: f, host: host, api: f.singleHost(host)}
	e.placeGatewayKey()
	m := e.putSecretsAndCreate()
	e.reachesItsHostsThroughTheGateway(m)

	// ADR 0082 item 2: a Machine of the host arrives at another from its own address, which the
	// other's ingress does not admit, never translated to the gateway's, which it admits at its
	// services' ports. The neighbour's egress rule holds the Machine's address, so only the
	// Machine's ingress decides.
	ip := e.addressOf(egressMachine)
	n := e.neighbour(machineapi.Rule{Prefix: ip + "/32", Protocol: "tcp", Ports: []machineapi.PortRange{{First: 8080, Last: 8080}}})
	r := e.exec(n, "/usr/bin/curl", "-sS", "--noproxy", "*", "--connect-timeout", "5", "--max-time", "10", "http://"+net.JoinHostPort(ip, probePort)+"/")
	assert.NotZero(t, r.ExitCode, "the neighbour does not reach the Machine's service: %s%s", r.Stdout, r.Stderr)
	assert.NotContains(t, string(r.Stdout), entryAnswer, "and has no answer of it")
	assert.Equal(t, entryAnswer, e.hostGet(net.JoinHostPort(ip, probePort)), "the control: the host, from the gateway, reaches it")

	// Nor does the gateway carry the Machine to another Machine of the host, whose ingress admits
	// the gateway's address (#1025): peerHost, on its list, resolves to the neighbour, inside the
	// Machine prefix the gateway refuses. curl -p sends a CONNECT for the http URL.
	nip := e.addressOf(n)
	e.sh(host, "printf %s "+distro.Quote(nip+" "+peerHost+"\n")+" >> /etc/hosts")
	r = e.exec(egressMachine, "/usr/bin/curl", "-sS", "-p", "--connect-timeout", "5", "--max-time", "10", "-o", "/dev/null",
		"-w", "%{http_connect}", "http://"+net.JoinHostPort(peerHost, probePort)+"/")
	assert.Equal(t, "403", strings.TrimSpace(string(r.Stdout)), "the gateway refuses the CONNECT to the neighbour: %s", r.Stderr)
	assert.Regexp(t, regexp.MustCompile(`egress refused .*host=`+regexp.QuoteMeta(peerHost)+` .*status=403 reason="the destination resolves only to addresses a workspace may not reach"`),
		e.journal(host, "mvm-egress.service"), "and records the refusal, for the neighbour's address")
	assert.Equal(t, entryAnswer, e.hostGet(net.JoinHostPort(nip, probePort)), "the control: the neighbour's service admits the gateway's address")
}

func TestFleet_AMachineReachesItsHostsThroughTheEgressGatewayWithItsSecretsUnderOrch(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 1, hosts: 1, vmMiB: 1024, vmCPUs: 4,
		orchArgs: func(int) []string { return []string{"--machine-zone=" + machineZone} }})
	host := f.hosts()[0]
	f.startEcho(host)
	f.startOrch()
	f.meshProfile(machinesMesh)
	f.enrollAndAdmit("eu-1")
	f.runProbe(host, nftProbe)
	e := &egressScenario{fleet: f, host: host, api: (&machineFleet{fleet: f}).callerClient()}
	pub := filepath.Join(t.TempDir(), "gateway.pub.pem")
	require.NoError(t, os.WriteFile(pub, []byte(e.placeGatewayKey()), 0o644))
	f.must(f.orch("gateway-key", "add", pub), "gateway-key add")
	m := e.putSecretsAndCreate()
	e.reachesItsHostsThroughTheGateway(m)

	// No process of the host reaches the gateway's port: the input chain drops and counts it, while
	// the Machine reaches it (the control, reachesItsHostsThroughTheGateway).
	before := f.counter(host, gatewayFromNoMachine)
	r := f.node(host).Run(t.Context(), "timeout 5 bash -c 'exec 3<>/dev/tcp/"+gatewayOf(host)+"/"+egressPort+"'", nil)
	assert.Error(t, r.Err, "a process of the host does not connect to the gateway's port: %s%s", r.Stdout, r.Stderr)
	eventually(t, "the input chain counts the host's connection to the gateway's port", func() bool {
		return f.counter(host, gatewayFromNoMachine) > before
	})
	assert.NotContains(t, f.journal(1, "mvm-orchd.service"), e.token, "orch's journal holds no value")
	e.storesNoValue(1, "/var/lib/mvm-orchd")
	removed := f.orch("gateway-key", "remove", e.keyID)
	require.Error(t, removed.Err, "orch keeps a key a secret is sealed to")
	assert.Contains(t, removed.Stderr, "409")
}

// storesNoValue checks that no file under the directories on host i holds a secret's value: orch's
// store and hostd's state hold it sealed (ADR 0104 item 4).
func (e *egressScenario) storesNoValue(i int, dirs ...string) {
	e.t.Helper()
	for _, v := range []string{e.token, e.other, e.llmKey} {
		r := e.node(i).Run(e.t.Context(), "grep -rlF "+distro.Quote(v)+" "+strings.Join(dirs, " "), nil)
		assert.Error(e.t, r.Err, "no file of %v on %s holds a value: %s", dirs, hostName(i), r.Stdout)
		assert.Empty(e.t, strings.TrimSpace(r.Stdout), "no file of %v on %s holds a value", dirs, hostName(i))
	}
}

// gatewayOf is host i's machine gateway, where its egress gateway listens.
func gatewayOf(i int) string { return fmt.Sprintf("10.77.%d.1", i) }

// startEcho has the control host serve naru-httpsecho at echoAddr with a certificate of a test CA
// for egressDomain's hosts, and has host i route echoPrefix to it, resolve the hosts to it and trust
// the CA. It runs before anything on host i reads the trust store.
func (f *fleet) startEcho(i int) {
	ca, crt, key := echoPKI(f.t)
	f.sh(1, "ip address add "+echoAddr+"/24 dev "+distro.FleetNIC+" && install -d -m 0700 "+echoEtc)
	f.put(1, echoEtc+"/echo.crt", 0o644, "root", crt)
	f.put(1, echoEtc+"/echo.key", 0o600, "root", key)
	f.runProbe(1, echoUnit, net.JoinHostPort(echoAddr, "443"), echoEtc+"/echo.crt", echoEtc+"/echo.key")

	var hosts strings.Builder
	for _, h := range []string{echoHost, otherHost, tunnelHost, unlistedHost, llmHost} {
		fmt.Fprintf(&hosts, "%s %s\n", echoAddr, h)
	}
	f.sh(i, "ip route add "+echoPrefix+" dev "+distro.FleetNIC+" && printf %s "+distro.Quote(hosts.String())+" >> /etc/hosts")
	f.put(i, echoCADir+"/naru945.crt", 0o644, "root", ca)
	f.sh(i, "update-ca-certificates")
}

// echoPKI is a throwaway CA and naru-httpsecho's certificate of it for egressDomain's hosts, PEM.
func echoPKI(t *testing.T) (ca, cert, key string) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "naru945 test CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caCert, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: echoHost},
		DNSNames:  []string{echoHost, otherHost, tunnelHost, unlistedHost, llmHost},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
	require.NoError(t, err)
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	enc := func(kind string, b []byte) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: b}))
	}
	return enc("CERTIFICATE", caDER), enc("CERTIFICATE", der), enc("PRIVATE KEY", kd)
}

// singleHost sets host i up as a single host, as docs/operations/naru/set-up-a-single-host.md has
// it, with mvmd's template the fleet's (its registry's CA) and the registry running, and returns the
// Machine API's client as the caller setup issued.
func (f *fleet) singleHost(i int) *machineapi.Client {
	t := f.t
	f.put(i, "/etc/mvmd/mvmd.json.tmpl", 0o644, "root", f.mvmdTemplate(i))
	f.put(i, "/etc/systemd/system/naru-registry.service", 0o644, "root", registryUnit)
	f.sh(i, "systemctl daemon-reload && systemctl enable --now naru-registry.service")
	var out struct {
		State, MachineAPI, Certificate, Key, CA string
	}
	line := f.sh(i, "mvmctl setup single-host --user root --caller "+egressCaller)
	require.NoError(t, json.Unmarshal([]byte(strings.TrimSpace(line)), &out), "setup's line: %s", line)
	require.Equal(t, "ready", out.State, "setup's line: %s", line)
	require.Equal(t, "https://127.0.0.1:7600", out.MachineAPI)

	pair, err := tls.X509KeyPair([]byte(f.read(i, out.Certificate)), []byte(f.read(i, out.Key)))
	require.NoError(t, err)
	pool := x509.NewCertPool()
	require.True(t, pool.AppendCertsFromPEM([]byte(f.read(i, out.CA))))
	hc := &http.Client{Timeout: time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{pair}, RootCAs: pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13,
	}}}
	api, err := machineapi.New("https://"+f.forwardTo(i, "127.0.0.1:7600"), hc)
	require.NoError(t, err)
	return api
}

// putSecretsAndCreate puts the caller's two secrets and creates the Machine that binds both, and
// returns it once it runs.
func (e *egressScenario) putSecretsAndCreate() machineapi.Machine {
	t := e.t
	ctx := t.Context()
	e.token, e.other, e.llmKey = randomValue(t), randomValue(t), randomValue(t)
	keys, err := e.api.GatewayKeys(ctx)
	require.NoError(t, err, "read the gateway keys")
	i := slices.IndexFunc(keys, func(k machineapi.GatewayKey) bool { return k.ID == e.keyID })
	require.GreaterOrEqual(t, i, 0, "the Machine API publishes the key placed on the host: %+v", keys)

	// A plaintext value is refused, and nothing is stored under the name.
	_, _, err = e.api.PutSecret(ctx, tokenSecret, machineapi.SecretRequest{Value: e.token, Hosts: []string{echoHost}})
	var refusal *machineapi.Error
	require.ErrorAs(t, err, &refusal, "a plaintext value is refused")
	assert.Equal(t, http.StatusUnprocessableEntity, refusal.Status)
	assert.NotContains(t, refusal.Message, e.token, "the refusal quotes no value")
	_, err = e.api.Secret(ctx, tokenSecret)
	require.Error(t, err, "the refused secret is not stored")

	for _, s := range []struct{ name, value, host string }{{tokenSecret, e.token, echoHost}, {otherSecret, e.other, otherHost}} {
		req, err := machineapi.SealSecret(keys[i], egressCaller, s.name, machineapi.SecretRequest{Hosts: []string{s.host}}, []byte(s.value), nil)
		require.NoError(t, err, "seal the secret %s", s.name)
		got, _, err := e.api.PutSecret(ctx, s.name, req)
		require.NoError(t, err, "put the secret %s", s.name)
		assert.Equal(t, e.keyID, got.KeyID)
	}
	llm, err := machineapi.SealSecret(keys[i], egressCaller, llmSecret, machineapi.SecretRequest{Hosts: []string{llmHost}, Provider: machineapi.ProviderLLM,
		LLM: &machineapi.LLM{Provider: machineapi.LLMOpenAI, AllowedModels: []string{llmModel}}}, []byte(e.llmKey), nil)
	require.NoError(t, err, "seal the llm secret")
	_, _, err = e.api.PutSecret(ctx, llmSecret, llm)
	require.NoError(t, err, "put the llm secret")
	spec := e.spec()
	spec.GatewayHosts = []string{echoHost, otherHost, tunnelHost, peerHost + ":" + probePort, llmHost}
	spec.SecretBindings = []machineapi.SecretBinding{{Placeholder: tokenPlaceholder, Secret: tokenSecret}, {Placeholder: otherPlaceholder, Secret: otherSecret},
		{Placeholder: llmPlaceholder, Secret: llmSecret}}
	_, _, err = e.api.CreateMachine(ctx, egressMachine, spec)
	require.NoError(t, err, "create the Machine")
	return e.awaitRunning(egressMachine)
}

// spec is a Machine of the clients image with the probe as its service, and the egress rules given.
func (e *egressScenario) spec(egress ...machineapi.Rule) machineapi.Spec {
	return machineapi.Spec{
		Image: clientsImage.Repository + "@" + clientsImage.Digest, CPU: 1, MemoryBytes: 256 << 20, RootDiskBytes: 1 << 30,
		Services:      []machineapi.Service{{Name: "probe", Port: 8080, Protocol: machineapi.ServiceHTTP}},
		NetworkPolicy: machineapi.NetworkPolicy{Egress: egress},
	}
}

// neighbour creates a Machine of the clients image with the egress rules given and no gateway
// hosts, and returns its name once it runs.
func (e *egressScenario) neighbour(egress ...machineapi.Rule) string {
	const name = "neighbour"
	_, _, err := e.api.CreateMachine(e.t.Context(), name, e.spec(egress...))
	require.NoError(e.t, err, "create the neighbour")
	e.awaitRunning(name)
	return name
}

func (e *egressScenario) awaitRunning(name string) machineapi.Machine {
	var got machineapi.Machine
	var last string
	e.t.Cleanup(func() {
		if e.t.Failed() && last != "" {
			e.t.Logf("%s: the caller's last view: %s", name, last)
		}
	})
	eventually(e.t, name+" runs", func() bool {
		var err error
		got, err = e.api.Machine(e.t.Context(), name)
		last = fmt.Sprintf("%+v %v", got.Status, err)
		return err == nil && got.Status.Phase == machineapi.PhaseRunning
	})
	return got
}

func randomValue(t *testing.T) string {
	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoError(t, err)
	return "naru945-value-" + hex.EncodeToString(b)
}

// exec runs the command in the Machine, as its entrypoint's environment has it.
func (e *egressScenario) exec(name string, command ...string) machineapi.ExecResult {
	e.t.Helper()
	r, err := e.api.Exec(e.t.Context(), name, machineapi.ExecRequest{Command: command, TimeoutSeconds: 60})
	require.NoError(e.t, err, "exec %v in %s", command, name)
	return r
}

// curlOutcome is what curl reports of a request: the destination's status and the proxy's answer to
// the CONNECT, each 000 where there was none, and curl's exit code.
type curlOutcome struct {
	status, connect string
	exit            int32
	stderr          string
}

// curl runs curl in the Machine with an https URL of host and the header "Authorization: Bearer
// <auth>", with the options given before it.
func (e *egressScenario) curl(name, host, auth string, opts ...string) curlOutcome {
	args := append([]string{"/usr/bin/curl", "-sS", "--connect-timeout", "5", "--max-time", "20", "-o", "/dev/null",
		"-w", "%{http_code} %{http_connect}", "-H", "Authorization: Bearer " + auth}, opts...)
	r := e.exec(name, append(args, "https://"+host+"/echo")...)
	o := curlOutcome{exit: r.ExitCode, stderr: string(r.Stderr)}
	if fs := strings.Fields(string(r.Stdout)); len(fs) == 2 {
		o.status, o.connect = fs[0], fs[1]
	}
	return o
}

// echoed reports whether naru-httpsecho printed a GET to host carrying auth as its bearer token.
func (e *egressScenario) echoed(host, path, auth string) bool {
	return e.echoedMethod(http.MethodGet, host, path, auth)
}

// echoedMethod is echoed for a request of the method given.
func (e *egressScenario) echoedMethod(method, host, path, auth string) bool {
	return strings.Contains(e.journal(1, echoUnit), fmt.Sprintf("naru945-echo: %s %s %s authorization=Bearer %s\n", host, method, path, auth))
}

// reachesItsHostsThroughTheGateway checks, on the Machine m that binds both secrets, every path the
// gateway carries and refuses, and the records it keeps.
func (e *egressScenario) reachesItsHostsThroughTheGateway(m machineapi.Machine) {
	t := e.t
	// curl and git put the placeholder in a header to the host the secret is allowed for, and the
	// destination receives the value in its place.
	eventually(t, "the Machine's curl reaches "+echoHost+" through the gateway", func() bool {
		return e.curl(egressMachine, echoHost, tokenPlaceholder).status == "200"
	})
	assert.True(t, e.echoed(echoHost, "/echo", e.token), "the destination received the value in place of the placeholder")
	assert.False(t, e.echoed(echoHost, "/echo", tokenPlaceholder), "and never the placeholder")
	git := e.exec(egressMachine, "/usr/bin/git", "-c", "http.extraHeader=Authorization: Bearer "+tokenPlaceholder,
		"ls-remote", "https://"+echoHost+repoPath)
	require.Zero(t, git.ExitCode, "git ls-remote: %s", git.Stderr)
	assert.Contains(t, string(git.Stdout), repoHead+"\trefs/heads/main", "git lists the repository's branch")
	assert.True(t, e.echoed(echoHost, repoPath+"/info/refs", e.token), "git's request carried the value")

	// The placeholder of a secret to a host it is not allowed for is refused, and nothing of the
	// request reaches the host; that host's own secret is put in (the control).
	got := e.curl(egressMachine, otherHost, tokenPlaceholder)
	assert.Equal(t, "403", got.status, "a placeholder to a host its secret is not allowed for: %+v", got)
	assert.False(t, e.echoed(otherHost, "/echo", e.token), "the value did not reach the other host")
	assert.False(t, e.echoed(otherHost, "/echo", tokenPlaceholder), "nor did the request")
	got = e.curl(egressMachine, otherHost, otherPlaceholder)
	assert.Equal(t, "200", got.status, "the control: the other host's secret is put in: %+v", got)
	assert.True(t, e.echoed(otherHost, "/echo", e.other))

	// A host of the Machine's list that no secret goes to is a tunnel: the gateway reads nothing
	// of it, so the placeholder arrives as it was sent.
	got = e.curl(egressMachine, tunnelHost, tokenPlaceholder)
	assert.Equal(t, "200", got.status, "a host with no secret is carried: %+v", got)
	assert.True(t, e.echoed(tunnelHost, "/echo", tokenPlaceholder), "with the placeholder unchanged")
	assert.False(t, e.echoed(tunnelHost, "/echo", e.token), "and without the value")

	// A host on no list is refused at the CONNECT, and so is every direct connection.
	got = e.curl(egressMachine, unlistedHost, tokenPlaceholder)
	assert.Equal(t, "403", got.connect, "the CONNECT to a host on no list: %+v", got)
	assert.False(t, e.echoed(unlistedHost, "/echo", tokenPlaceholder))
	direct := []string{"--noproxy", "*", "--resolve", echoHost + ":443:" + echoAddr}
	got = e.curl(egressMachine, echoHost, "direct", direct...)
	assert.NotZero(t, got.exit, "the Machine does not reach the destination directly: %+v", got)
	assert.False(t, e.echoed(echoHost, "/echo", "direct"))
	r := e.exec(egressMachine, "/usr/bin/curl", "-sS", "--noproxy", "*", "--connect-timeout", "5", "--max-time", "10",
		"-k", "https://"+net.JoinHostPort(gatewayOf(e.host), hostPort)+"/")
	assert.NotZero(t, r.ExitCode, "nor the host's API at the gateway's address: %s", r.Stderr)

	// A direct egress exception of the spec still reaches its destination, and the Machine with it
	// alone reaches nothing through the gateway. The neighbour binds no secret, so hostd puts no CA
	// in it and the image holds no bundle: -k, since what is checked is the path, not the trust.
	n := e.neighbour(machineapi.Rule{Prefix: echoAddr + "/32", Protocol: "tcp", Ports: []machineapi.PortRange{{First: 443, Last: 443}}})
	got = e.curl(n, echoHost, "exception", append(direct, "-k")...)
	assert.Equal(t, "200", got.status, "the direct exception reaches the destination: %+v", got)
	assert.True(t, e.echoed(echoHost, "/echo", "exception"))
	got = e.curl(n, echoHost, "no-workspace")
	assert.Equal(t, "403", got.connect, "a Machine with no gateway hosts is carried nowhere: %+v", got)
	assert.False(t, e.echoed(echoHost, "/echo", "no-workspace"))
	require.NoError(t, e.api.DeleteMachine(t.Context(), n), "delete the neighbour")
	eventually(t, "the neighbour is gone", func() bool {
		_, err := e.api.Machine(t.Context(), n)
		return err != nil
	})

	// With the gateway stopped, nothing leaves: it fails closed. Started again, hostd gives it its
	// table and the Machine reaches the host again.
	e.sh(e.host, "systemctl stop mvm-egress.service")
	got = e.curl(egressMachine, echoHost, "stopped")
	assert.NotZero(t, got.exit, "with the gateway stopped the Machine reaches nothing: %+v", got)
	got = e.curl(egressMachine, echoHost, "stopped", direct...)
	assert.NotZero(t, got.exit, "not even directly: %+v", got)
	assert.False(t, e.echoed(echoHost, "/echo", "stopped"))
	e.sh(e.host, "systemctl start mvm-egress.service")
	eventually(t, "the Machine reaches "+echoHost+" once the gateway runs again", func() bool {
		return e.curl(egressMachine, echoHost, tokenPlaceholder).status == "200"
	})

	// The gateway's journal records each request with the Machine's id and the secrets' names, and
	// no journal of the host holds a value.
	journal := e.journal(e.host, "mvm-egress.service")
	forwarded := regexp.MustCompile(`egress request .*workspace=` + regexp.QuoteMeta(m.ID) + ` .*host=` + regexp.QuoteMeta(echoHost) + ` .*outcome=forwarded status=200 secrets=\[` + regexp.QuoteMeta(egressCaller+"/"+tokenSecret) + `\]`)
	assert.Regexp(t, forwarded, journal, "the gateway records the request with the Machine's id and the secret's name")
	assert.Regexp(t, regexp.MustCompile(`egress refused .*workspace=`+regexp.QuoteMeta(m.ID)+` .*host=`+regexp.QuoteMeta(otherHost)+` .*status=403`), journal, "and the refusal")
	assert.Regexp(t, regexp.MustCompile(`egress tunnel .*workspace=`+regexp.QuoteMeta(m.ID)+` .*host=`+regexp.QuoteMeta(tunnelHost)+` .*outcome=carried`), journal, "and the tunnel")
	assert.Regexp(t, regexp.MustCompile(`egress refused .*host=`+regexp.QuoteMeta(unlistedHost)+` .*status=403`), journal, "and the CONNECT to a host on no list")
	all := e.node(e.host).Journal(t.Context())
	for _, v := range []string{e.token, e.other} {
		assert.NotContains(t, all, v, "the host's journal holds no value")
	}
	e.storesNoValue(e.host, "/var/lib/mvm-hostd", "/var/lib/mvm-egress")
	e.callsAModelAPIThroughTheLLMListener(m)
}

// callsAModelAPIThroughTheLLMListener checks, on the Machine m that binds the llm secret, that it
// reaches the model API at the gateway's LLM listener with its placeholder, that the model API
// receives the key and the Machine never does, that the gateway refuses another model and another
// token, that a CONNECT to the model API's host tunnels untouched, and that the gateway logs the
// minute's usage (ADR 0111).
func (e *egressScenario) callsAModelAPIThroughTheLLMListener(m machineapi.Machine) {
	t := e.t
	complete := func(token, model string) (string, string) {
		// No --noproxy: the no_proxy hostd sets has curl reach the gateway's address directly.
		r := e.exec(egressMachine, "/usr/bin/curl", "-sS", "--connect-timeout", "5", "--max-time", "20",
			"-w", "\n%{http_code}", "-H", "Authorization: Bearer "+token, "-H", "Content-Type: application/json",
			"-d", `{"model":"`+model+`","messages":[{"role":"user","content":"naru945-prompt"}]}`,
			"http://"+net.JoinHostPort(gatewayOf(e.host), llmPort)+"/llm/"+llmSecret+"/v1/chat/completions")
		out := string(r.Stdout)
		i := strings.LastIndexByte(out, '\n')
		if i < 0 {
			return "", out + string(r.Stderr)
		}
		return out[i+1:], out[:i]
	}
	var body string
	eventually(t, "the Machine's request reaches the model API through the LLM listener", func() bool {
		var status string
		status, body = complete(llmPlaceholder, llmModel)
		return status == "200"
	})
	assert.Contains(t, body, "naru945-completion", "the model API's answer comes back")
	assert.NotContains(t, body, e.llmKey, "and holds no key")
	assert.True(t, e.echoedMethod(http.MethodPost, llmHost, "/v1/chat/completions", e.llmKey), "the model API received the key in place of the placeholder")
	assert.False(t, e.echoedMethod(http.MethodPost, llmHost, "/v1/chat/completions", llmPlaceholder), "and never the placeholder")

	status, _ := complete(llmPlaceholder, "naru945-other-model")
	assert.Equal(t, "403", status, "a model the secret does not allow")
	status, _ = complete("naru945-not-the-placeholder", llmModel)
	assert.Equal(t, "401", status, "a token that is not the binding's")
	got := e.curl(egressMachine, llmHost, llmPlaceholder)
	assert.Equal(t, "200", got.status, "a CONNECT to the model API's host is carried: %+v", got)
	assert.True(t, e.echoed(llmHost, "/echo", llmPlaceholder), "as a tunnel, with the placeholder unchanged")
	assert.False(t, e.echoed(llmHost, "/echo", e.llmKey), "and without the key")

	usage := regexp.MustCompile(`egress llm usage workspace=` + regexp.QuoteMeta(m.ID) + ` secret=` + regexp.QuoteMeta(egressCaller+"/"+llmSecret) +
		` model=` + llmModel + ` minute=\S+ requests=1 inputTokens=11 outputTokens=13 `)
	eventually(t, "the gateway logs the minute's usage of the llm secret", func() bool {
		return usage.MatchString(e.journal(e.host, "mvm-egress.service"))
	})
	all := e.node(e.host).Journal(t.Context())
	for _, v := range []string{e.llmKey, "naru945-prompt"} {
		assert.NotContains(t, all, v, "the host's journal holds no key and no prompt")
	}
}

// addressOf is the Machine's IPv4 address, as its kernel's local routes hold it, which curl reads
// (the image has no other program that reads a file of /proc).
func (e *egressScenario) addressOf(name string) string {
	r := e.exec(name, "/usr/bin/curl", "-sS", "file:///proc/net/fib_trie")
	require.Zero(e.t, r.ExitCode, "read the Machine's routes: %s", r.Stderr)
	b := r.Stdout
	for _, m := range regexp.MustCompile(`\|-- (\d+\.\d+\.\d+\.\d+)\n\s+/32 host LOCAL`).FindAllStringSubmatch(string(b), -1) {
		if strings.HasPrefix(m[1], fmt.Sprintf("10.77.%d.", e.host)) {
			return m[1]
		}
	}
	require.Failf(e.t, "the Machine has no address of the host's prefix", "%s", b)
	return ""
}

// hostGet is the answer to GET / at addr, a Machine's, from host i itself, over its SSH.
func (e *egressScenario) hostGet(addr string) string {
	cl := &http.Client{Timeout: 10 * time.Second}
	resp, err := cl.Get("http://" + e.forwardTo(e.host, addr) + "/")
	if err != nil {
		return err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
