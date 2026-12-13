package singlehost_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/singlehost"
)

// authority is a TEST-ONLY authority standing for one of the signer's.
type authority struct {
	key  *ecdsa.PrivateKey
	cert *x509.Certificate
}

func newAuthority(t *testing.T, cn string) authority {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(10 * 365 * 24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return authority{key: key, cert: cert}
}

// issue is a leaf of a, for cn of role, valid from now until notAfter, which names 127.0.0.1.
func (a authority) issue(t *testing.T, cn string, role identity.Role, pub any, notAfter time.Time, usage x509.ExtKeyUsage) *x509.Certificate {
	t.Helper()
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: serial.Add(serial, big.NewInt(2)), Subject: pkix.Name{CommonName: cn, OrganizationalUnit: []string{string(role)}},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: notAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, pub, a.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// host is a TEST-ONLY host: a file tree, the programs setup runs, the signer and the Machine API,
// each a stand-in that records what it is asked and does what the real one leaves behind.
type host struct {
	t                  *testing.T
	root               string
	operator, hostAuth authority
	now                time.Time
	// conditions is what the check reads; imageCacheMet turns the image cache's condition met.
	conditions    []hostcheck.Result
	imageCacheMet bool
	ensured       int
	calls         [][]string
	issued        []identity.CallerRequest
	signerUp      bool
	// callerDays is how long a caller's certificate the signer issues is valid.
	callerDays int
	// probeErr is what the Machine API probe answers, and probed what it was asked.
	probeErr error
	probed   []singlehost.Caller
	// proxyErr is what mvm-proxy's health answers, and proxyProbed how often it was asked.
	proxyErr    error
	proxyProbed int
}

const gateway = "10.77.0.1"

// shippedTemplate is the shape of the template the mvmd package ships: not JSON until executed.
const shippedTemplate = `{
  "state_dir": "/var/lib/mvmd",
  "firecracker": {"kernels": {{json .kernels}}},
  "network": {"ipv4_prefix": "10.77.0.0/24", "ipv4_gateway": "` + gateway + `"}
}
`

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{t: t, root: t.TempDir(), operator: newAuthority(t, "operator"), hostAuth: newAuthority(t, "host"), now: time.Now(), callerDays: identity.MaxCallerDays}
	for _, c := range []string{"Linux 6.12 or later", hostcheck.KVM, hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir)} {
		h.conditions = append(h.conditions, hostcheck.Result{Condition: c})
	}
	for _, f := range []string{"/usr/bin/mvmd", "/usr/lib/mvmd/guest/guest.json", "/usr/bin/mvm-hostd", "/usr/bin/mvm-signer", "/usr/bin/mvm-egress", "/usr/bin/mvm-proxy"} {
		h.write(f, "packaged", 0o755)
	}
	h.write(singlehost.ShippedTemplate, shippedTemplate, 0o644)
	return h
}

func (h *host) path(p string) string { return filepath.Join(h.root, p) }

func (h *host) write(p, content string, mode os.FileMode) {
	h.t.Helper()
	require.NoError(h.t, os.MkdirAll(filepath.Dir(h.path(p)), 0o755))
	require.NoError(h.t, os.WriteFile(h.path(p), []byte(content), mode))
}

func (h *host) read(p string) string {
	h.t.Helper()
	b, err := os.ReadFile(h.path(p))
	require.NoError(h.t, err)
	return string(b)
}

func (h *host) exists(p string) bool {
	_, err := os.Lstat(h.path(p))
	return err == nil
}

// setup runs Setup for the caller garam, given to alice.
func (h *host) setup() (singlehost.Outcome, string, error) {
	return h.setupWith(singlehost.Options{Caller: "garam", User: "alice", ImageCacheBytes: 64 << 30})
}

func (h *host) setupWith(o singlehost.Options) (singlehost.Outcome, string, error) {
	var log bytes.Buffer
	sh := singlehost.Host{
		Root: h.root, Check: h.check, ImageCache: h, Commands: h, Signer: h, Log: &log,
		Probe:      func(_ context.Context, c singlehost.Caller) error { h.probed = append(h.probed, c); return h.probeErr },
		ProxyProbe: func(context.Context) error { h.proxyProbed++; return h.proxyErr },
		Now:        func() time.Time { return h.now }, Wait: 30 * time.Millisecond, Poll: time.Millisecond,
	}
	out, err := sh.Setup(context.Background(), o)
	return out, log.String(), err
}

func (h *host) check() []hostcheck.Result {
	out := slices.Clone(h.conditions)
	for i, r := range out {
		if r.Condition == hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir) && h.imageCacheMet {
			out[i].Missing = ""
		}
	}
	return out
}

func (h *host) miss(condition, why string) {
	for i, r := range h.conditions {
		if r.Condition == condition {
			h.conditions[i].Missing = why
			return
		}
	}
	h.conditions = append(h.conditions, hostcheck.Result{Condition: condition, Missing: why})
}

// Ensure stands for host image-cache.
func (h *host) Ensure(_ context.Context, size int64) (string, error) {
	h.ensured++
	h.imageCacheMet = true
	return fmt.Sprintf("made the image cache of %d GiB", size>>30), nil
}

// Run stands for install, runuser with mvm-signer init, systemctl and chown.
func (h *host) Run(_ context.Context, name string, args ...string) (string, error) {
	h.calls = append(h.calls, append([]string{name}, args...))
	switch name {
	case "install":
		return "", os.MkdirAll(args[len(args)-1], 0o700)
	case "runuser":
		return "", h.signerInit(args)
	case "systemctl":
		if (args[0] == "enable" || args[0] == "restart") && slices.Contains(args, "mvm-signer.service") {
			h.signerUp = true
			for _, f := range []string{"tls.crt", "tls.key", "client-ca.crt"} {
				h.write(singlehost.SignerNodeDir+"/"+f, f, 0o600)
			}
		}
		return "", nil
	case "chown":
		return "", nil
	}
	return "", fmt.Errorf("the test host has no %s", name)
}

// signerInit stands for runuser -u mvm-signer -- mvm-signer init: it issues root's certificate once
// and gives the one it kept to a run again.
func (h *host) signerInit(args []string) error {
	flag := func(name string) string {
		i := slices.Index(args, name)
		require.GreaterOrEqual(h.t, i, 0, "init is given %s", name)
		return args[i+1]
	}
	require.Equal(h.t, []string{"-u", "mvm-signer", "--", "mvm-signer", "init"}, args[:5])
	kept := filepath.Join(flag("--dir"), "root.der")
	der, err := os.ReadFile(kept)
	if errors.Is(err, os.ErrNotExist) {
		csrDER, err := os.ReadFile(flag("--root-csr"))
		require.NoError(h.t, err)
		csr, err := x509.ParseCertificateRequest(csrDER)
		require.NoError(h.t, err)
		_, err = identity.ParseRecoveryPublic(must(os.ReadFile(flag("--recovery-public"))))
		require.NoError(h.t, err, "init is given the recovery key's public half")
		der = h.operator.issue(h.t, "root", identity.RoleRoot, csr.PublicKey, h.now.Add(365*24*time.Hour), x509.ExtKeyUsageClientAuth).Raw
		require.NoError(h.t, os.WriteFile(kept, der, 0o600))
		require.NoError(h.t, os.WriteFile(filepath.Join(flag("--dir"), "recovery-public.json"), []byte("{}"), 0o600))
	}
	require.NoError(h.t, os.WriteFile(flag("--root-cert"), der, 0o644))
	return os.WriteFile(flag("--revocation-public-key"), []byte("revocation key\n"), 0o644)
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// Authorities stands for the signer's GET /v1/ca, which answers once the signer runs.
func (h *host) Authorities(context.Context) (identity.Authorities, error) {
	if !h.signerUp {
		return identity.Authorities{}, errors.New("the signer does not run")
	}
	return identity.Authorities{Operator: h.operator.cert.Raw, Host: h.hostAuth.cert.Raw}, nil
}

// IssueCaller stands for the signer's /v1/caller-issue: it takes only root's signed request.
func (h *host) IssueCaller(_ context.Context, signed []byte) (identity.Issued, error) {
	roots := x509.NewCertPool()
	roots.AddCert(h.operator.cert)
	who, body, err := identity.VerifyRequest(signed, identity.ActionIssueCaller, roots, &identity.CRL{}, h.now)
	if err != nil {
		return identity.Issued{}, err
	}
	if who.Role != identity.RoleRoot {
		return identity.Issued{}, fmt.Errorf("%s may not issue a caller", who.Role)
	}
	var req identity.CallerRequest
	require.NoError(h.t, json.Unmarshal(body, &req))
	h.issued = append(h.issued, req)
	csr, err := x509.ParseCertificateRequest(req.CSR)
	require.NoError(h.t, err)
	cert := h.operator.issue(h.t, req.Name, identity.RoleCaller, csr.PublicKey, h.now.Add(time.Duration(h.callerDays)*24*time.Hour), x509.ExtKeyUsageClientAuth)
	return identity.Issued{Certificate: cert.Raw, Serial: cert.SerialNumber.Text(16), NotAfter: cert.NotAfter}, nil
}

// ran reports the calls of name, each without the name.
func (h *host) ran(name string) [][]string {
	var out [][]string
	for _, c := range h.calls {
		if c[0] == name {
			out = append(out, c[1:])
		}
	}
	return out
}

func (h *host) callerCert() *x509.Certificate {
	h.t.Helper()
	b, _ := pem.Decode([]byte(h.read(singlehost.CallersDir + "/garam/tls.crt")))
	require.NotNil(h.t, b)
	cert, err := x509.ParseCertificate(b.Bytes)
	require.NoError(h.t, err)
	return cert
}

func TestSetup_SetsAFreshHostUpAndIssuesTheCallerACertificate(t *testing.T) {
	h := newHost(t)
	out, log, err := h.setup()
	require.NoError(t, err, log)
	require.Equal(t, singlehost.Ready, out.State)

	assert.Equal(t, singlehost.Caller{
		Name: "garam", MachineAPI: "https://127.0.0.1:7600", Certificate: "/var/lib/mvmctl/callers/garam/tls.crt",
		Key: "/var/lib/mvmctl/callers/garam/tls.key", CA: "/var/lib/mvmctl/callers/garam/ca.crt", NotAfter: out.Caller.NotAfter,
		Proxy: "127.0.0.1:7643", ProxyCA: "/var/lib/mvmctl/callers/garam/proxy-ca.crt", GatewayKey: "/var/lib/mvmctl/callers/garam/gateway-key.pem",
	}, out.Caller)
	cert := h.callerCert()
	assert.Equal(t, "garam", cert.Subject.CommonName)
	roots := x509.NewCertPool()
	roots.AddCert(h.operator.cert)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	require.NoError(t, err, "the caller's certificate is the signer's operator authority's")
	assert.Equal(t, cert.NotAfter, out.Caller.NotAfter)
	kb, _ := pem.Decode([]byte(h.read(out.Caller.Key)))
	key, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	require.NoError(t, err)
	assert.True(t, key.(*ecdsa.PrivateKey).PublicKey.Equal(cert.PublicKey), "the key is the certificate's")
	assert.Equal(t, []identity.CallerRequest{{Name: "garam", Days: identity.MaxCallerDays, CSR: h.issued[0].CSR}}, h.issued)
	ca, _ := pem.Decode([]byte(h.read(out.Caller.CA)))
	assert.Equal(t, h.hostAuth.cert.Raw, ca.Bytes, "the caller trusts the host authority, which the Machine API's certificate chains to")
	for p, mode := range map[string]os.FileMode{out.Caller.Key: 0o600, out.Caller.Certificate: 0o644, singlehost.CallersDir + "/garam": 0o700, singlehost.Dir: 0o700, singlehost.Dir + "/root.person": 0o600, singlehost.Dir + "/passphrase": 0o600, singlehost.Dir + "/recovery.key": 0o600} {
		info, err := os.Stat(h.path(p))
		require.NoError(t, err, p)
		assert.Equal(t, mode, info.Mode().Perm(), p)
	}
	assert.Contains(t, h.ran("chown"), []string{"-R", "alice:", h.path(singlehost.CallersDir + "/garam")}, "the caller's files are its user's")

	pass := strings.TrimSpace(h.read(singlehost.Dir + "/passphrase"))
	root, err := identity.DecryptPerson(pass, []byte(h.read(singlehost.Dir+"/root.person")))
	require.NoError(t, err, "root's person file opens with the passphrase beside it")
	role, err := identity.RoleOf(root.Cert)
	require.NoError(t, err)
	assert.Equal(t, identity.RoleRoot, role)
	assert.False(t, h.exists(singlehost.Dir+"/root.key"), "the plain key is removed once the person file holds it")
	assert.False(t, h.exists("/run/mvm-signer-init"), "the hand-off directory is removed")
	assert.Equal(t, "revocation key\n", h.read(singlehost.Dir+"/revocation.pub"))
	_, err = identity.DecryptRecovery(pass, []byte(h.read(singlehost.Dir+"/recovery.key")))
	require.NoError(t, err, "the recovery key is kept, encrypted under the passphrase")

	assert.Equal(t, shippedTemplate, h.read(singlehost.Template), "mvmd's template is the shipped one")
	assert.Equal(t, "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\n"+
		"MVM_SIGNER_ARGS=--node-id=localhost --node-name=127.0.0.1 --node-dir=/var/lib/mvm-signer/node\n", h.read(singlehost.SignerEnv))
	assert.Equal(t, "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\n"+
		"MVM_HOSTD_ARGS=--listen=127.0.0.1:7443 --cert=/var/lib/mvm-signer/node/tls.crt --key=/var/lib/mvm-signer/node/tls.key --client-ca=/var/lib/mvm-signer/node/client-ca.crt --signer-pair"+
		" --revocation-public-key=/var/lib/mvmctl/single-host/revocation.pub --revocation-signer-socket=/run/mvm-signer/signer.sock"+
		" --machine-zone=garam.run --machine-api-addr=127.0.0.1:7600 --machine-gateway=10.77.0.1 --host-file=/etc/mvmd/hostd/host.json"+
		" --proxy-health-addr=127.0.0.1:7480 --proxy-tls-port=7643 --machine-caller-only\n", h.read(singlehost.HostdEnv))
	assert.Equal(t, "{\"labels\":{}}\n", h.read(singlehost.HostFile), "the host file hostd places each Machine by, with no region and no labels")
	assert.Contains(t, h.read(singlehost.HostdDropIn), "\n[Unit]\nWants=mvm-signer.service\nAfter=mvm-signer.service\n")

	assert.Equal(t, [][]string{
		{"daemon-reload"},
		{"enable", "--now", "mvm-signer.service"}, {"restart", "mvm-signer.service"},
		{"enable", "--now", "mvmd.service", "mvm-egress.service", "mvm-hostd.service", "mvm-proxy.service"}, {"restart", "mvm-egress.service", "mvm-hostd.service", "mvm-proxy.service"},
	}, h.ran("systemctl"), "the signer runs before hostd, which reads it at its start")
	assert.Equal(t, []singlehost.Caller{out.Caller}, h.probed, "setup ends once the Machine API answers the caller")
	assert.Equal(t, 1, h.proxyProbed, "and mvm-proxy forwards on hostd's routes")
	assert.Zero(t, h.ensured, "the image cache took fs-verity already")
}

// zonePair is the zone's certificate and key mvm-proxy serves, and the authority the caller is given.
func (h *host) zonePair(c singlehost.Caller) (cert *x509.Certificate, key *ecdsa.PrivateKey, ca *x509.Certificate) {
	h.t.Helper()
	parse := func(p string) *x509.Certificate {
		b, _ := pem.Decode([]byte(h.read(p)))
		require.NotNil(h.t, b, p)
		cert, err := x509.ParseCertificate(b.Bytes)
		require.NoError(h.t, err, p)
		return cert
	}
	kb, _ := pem.Decode([]byte(h.read(singlehost.ZoneKey)))
	require.NotNil(h.t, kb)
	k, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	require.NoError(h.t, err)
	return parse(singlehost.ZoneCert), k.(*ecdsa.PrivateKey), parse(c.ProxyCA)
}

func TestSetup_RunsTheProxyOnTheLoopbackForTheMachinesCallersAlone(t *testing.T) {
	h := newHost(t)
	out, log, err := h.setup()
	require.NoError(t, err, log)

	assert.Equal(t, "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\n"+
		"MVM_PROXY_ARGS=--listen=127.0.0.1:7643 --cert=/etc/mvmd/proxy/zone.crt --key=/etc/mvmd/proxy/zone.key"+
		" --routes-file=/var/lib/naru/proxy-routes/routes.json --revision-file=/run/mvm-proxy/revision --health-addr=127.0.0.1:7480\n", h.read(singlehost.ProxyEnv),
		"the proxy listens on the loopback alone and answers no plain HTTP")
	assert.Contains(t, h.read(singlehost.HostdEnv), " --proxy-health-addr=127.0.0.1:7480 --proxy-tls-port=7643 --machine-caller-only\n",
		"hostd writes the proxy's routes, each its Machine's caller's alone")

	cert, key, ca := h.zonePair(out.Caller)
	assert.True(t, key.PublicKey.Equal(cert.PublicKey), "the zone's key is its certificate's")
	assert.Equal(t, h.read(singlehost.ZoneAuthority), h.read(out.Caller.ProxyCA), "the caller trusts the zone authority")
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "m-a1b2c3.garam.run", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err, "the zone's certificate covers a Machine's stable name and chains to the authority the caller is given")
	assert.Equal(t, []string{"garam.run"}, ca.PermittedDNSDomains, "the authority vouches for no name outside the zone")
	assert.True(t, ca.PermittedDNSDomainsCritical)
	for p, mode := range map[string]os.FileMode{singlehost.ZoneKey: 0o640, singlehost.ZoneCert: 0o644, singlehost.Dir + "/zone-ca.key": 0o600, out.Caller.ProxyCA: 0o644} {
		info, err := os.Stat(h.path(p))
		require.NoError(t, err, p)
		assert.Equal(t, mode, info.Mode().Perm(), p)
	}
	assert.Contains(t, h.ran("chown"), []string{"root:mvm-proxy", h.path(singlehost.ZoneKey)}, "the proxy's group reads the zone's key")
	for _, d := range []string{"/etc/mvmd/proxy", "/var/lib/naru/proxy-routes"} {
		assert.Contains(t, h.ran("install"), []string{"-d", "-o", "root", "-g", "mvm-proxy", "-m", "0750", h.path(d)}, d)
	}
	assert.Contains(t, log, "mvm-proxy forwards the Machines' services at 127.0.0.1:7643 for their callers alone")
}

func TestSetup_IssuesTheZoneAgainWhereItIsNotTheAuthoritysOrItsKeys(t *testing.T) {
	h := newHost(t)
	first, _, err := h.setup()
	require.NoError(t, err)
	authority := h.read(singlehost.ZoneAuthority)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	h.write(singlehost.ZoneKey, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), 0o640)
	h.calls = nil

	_, _, err = h.setup()
	require.NoError(t, err)
	cert, zoneKey, _ := h.zonePair(first.Caller)
	assert.True(t, zoneKey.PublicKey.Equal(cert.PublicKey), "a certificate for the key is issued")
	assert.False(t, zoneKey.Equal(key), "for a new key")
	assert.Equal(t, authority, h.read(singlehost.ZoneAuthority), "the authority is kept")
	assert.Contains(t, h.ran("systemctl"), []string{"restart", "mvm-proxy.service"}, "the proxy serves the new pair")
}

func TestSetup_MakesTheZoneAuthorityAgainWithinItsLastThirtyDays(t *testing.T) {
	h := newHost(t)
	// The authority setup made ten years ago ends in 29 days, and so does the certificate it issued.
	old := newAuthority(t, "zone")
	old.cert = selfSigned(t, old.key, h.now.Add(29*24*time.Hour))
	h.write(singlehost.ZoneAuthority, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: old.cert.Raw})), 0o644)
	h.write(singlehost.Dir+"/zone-ca.key", pkcs8(t, old.key), 0o600)
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leaf := zoneLeaf(t, old, &leafKey.PublicKey)
	h.write(singlehost.ZoneCert, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})), 0o644)
	h.write(singlehost.ZoneKey, pkcs8(t, leafKey), 0o640)

	out, log, err := h.setup()
	require.NoError(t, err, log)
	cert, _, ca := h.zonePair(out.Caller)
	assert.NotEqual(t, old.cert.Raw, ca.Raw, "a new authority")
	assert.True(t, ca.NotAfter.After(h.now.Add(9*365*24*time.Hour)), "valid for years")
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "m-a1b2c3.garam.run", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	require.NoError(t, err, "the zone's certificate is the new authority's")
	assert.Contains(t, h.ran("systemctl"), []string{"restart", "mvm-egress.service", "mvm-hostd.service", "mvm-proxy.service"})

	// Control: 31 days before its end the authority and its certificate are kept.
	h2 := newHost(t)
	old.cert = selfSigned(t, old.key, h2.now.Add(31*24*time.Hour))
	leaf = zoneLeaf(t, old, &leafKey.PublicKey)
	h2.write(singlehost.ZoneAuthority, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: old.cert.Raw})), 0o644)
	h2.write(singlehost.Dir+"/zone-ca.key", pkcs8(t, old.key), 0o600)
	h2.write(singlehost.ZoneCert, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})), 0o644)
	h2.write(singlehost.ZoneKey, pkcs8(t, leafKey), 0o640)
	out, _, err = h2.setup()
	require.NoError(t, err)
	_, _, ca = h2.zonePair(out.Caller)
	assert.Equal(t, old.cert.Raw, ca.Raw, "control: the authority is kept")
	assert.Equal(t, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf.Raw})), h2.read(singlehost.ZoneCert), "control: its certificate is kept")
}

// zoneLeaf is the zone's certificate for pub, as setup issues it from a.
func zoneLeaf(t *testing.T, a authority, pub any) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(8), Subject: pkix.Name{CommonName: "*.garam.run"}, DNSNames: []string{"*.garam.run"},
		NotBefore: a.cert.NotBefore, NotAfter: a.cert.NotAfter,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.cert, pub, a.key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

// selfSigned is a zone authority of key, the zone's alone, valid until notAfter.
func selfSigned(t *testing.T, key *ecdsa.PrivateKey, notAfter time.Time) *x509.Certificate {
	t.Helper()
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "zone"}, NotBefore: notAfter.Add(-10 * 365 * 24 * time.Hour), NotAfter: notAfter,
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, PermittedDNSDomains: []string{"garam.run"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return cert
}

func pkcs8(t *testing.T, key *ecdsa.PrivateKey) string {
	t.Helper()
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestSetup_RefusesAZoneCertificateOrKeyItDidNotWrite(t *testing.T) {
	other := newAuthority(t, "the site's")
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	theirs := other.issue(t, "*.garam.run", identity.RoleCaller, &key.PublicKey, time.Now().Add(90*24*time.Hour), x509.ExtKeyUsageServerAuth)
	for name, c := range map[string]struct {
		files map[string]string
		want  string
	}{
		"another authority's certificate": {map[string]string{singlehost.ZoneCert: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: theirs.Raw})), singlehost.ZoneKey: pkcs8(t, key)},
			"/etc/mvmd/proxy/zone.crt was not written by setup single-host"},
		"a key without a certificate": {map[string]string{singlehost.ZoneKey: pkcs8(t, key)},
			"/etc/mvmd/proxy/zone.key is there without /etc/mvmd/proxy/zone.crt, so it was not written by setup single-host"},
		"a certificate that is no PEM": {map[string]string{singlehost.ZoneCert: "not PEM\n"}, "/etc/mvmd/proxy/zone.crt was not written by setup single-host"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			for f, content := range c.files {
				h.write(f, content, 0o640)
			}
			_, _, err := h.setup()
			require.ErrorContains(t, err, c.want)
			assert.Empty(t, h.calls, "nothing is made or started")
			assert.False(t, h.exists(singlehost.ProxyEnv), "no file is written")
			for f, content := range c.files {
				assert.Equal(t, content, h.read(f), "%s is kept", f)
			}
		})
	}
}

func TestSetup_FailsWhereTheProxyNeverForwards(t *testing.T) {
	h := newHost(t)
	h.proxyErr = errors.New("mvm-proxy has loaded no routes from hostd yet")
	_, _, err := h.setup()
	require.ErrorContains(t, err, "mvm-proxy at 127.0.0.1:7480 to forward on the routes hostd writes: mvm-proxy has loaded no routes from hostd yet; journalctl -u mvm-proxy -u mvm-hostd says why")
	assert.Greater(t, h.proxyProbed, 1, "it asks again until the wait ends")
}

func TestSetup_RunAgainKeepsWhatIsThereAndRestartsNothing(t *testing.T) {
	h := newHost(t)
	first, _, err := h.setup()
	require.NoError(t, err)
	files := map[string]string{}
	for _, f := range []string{singlehost.Dir + "/root.person", singlehost.Dir + "/passphrase", singlehost.Dir + "/recovery.key", singlehost.SignerEnv, singlehost.HostdEnv, singlehost.HostdDropIn, singlehost.HostFile, first.Caller.Certificate, first.Caller.Key,
		singlehost.ProxyEnv, singlehost.ZoneCert, singlehost.ZoneKey, singlehost.ZoneAuthority, first.Caller.ProxyCA,
		singlehost.EgressEnv, singlehost.GatewayKey, first.Caller.GatewayKey} {
		files[f] = h.read(f)
	}
	h.calls = nil

	again, log, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, first, again)
	for f, content := range files {
		assert.Equal(t, content, h.read(f), f)
	}
	assert.Len(t, h.issued, 1, "the caller's certificate is not issued again")
	assert.Empty(t, h.ran("runuser"), "the signer is not initialised again")
	assert.Equal(t, [][]string{{"daemon-reload"}, {"enable", "--now", "mvm-signer.service"}, {"enable", "--now", "mvmd.service", "mvm-egress.service", "mvm-hostd.service", "mvm-proxy.service"}}, h.ran("systemctl"))
	assert.Contains(t, log, "kept root's person file")
	assert.Contains(t, log, "kept the zone's certificate")
	assert.Contains(t, log, "kept garam's certificate")
	assert.Contains(t, log, "kept the gateway key")
}

func TestSetup_IssuesTheCallerAgainWithinItsLastThirtyDays(t *testing.T) {
	h := newHost(t)
	first, _, err := h.setup()
	require.NoError(t, err)

	h.now = first.Caller.NotAfter.Add(-31 * 24 * time.Hour)
	_, _, err = h.setup()
	require.NoError(t, err)
	assert.Len(t, h.issued, 1, "control: 31 days before its end the certificate is kept")

	h.now = first.Caller.NotAfter.Add(-29 * 24 * time.Hour)
	again, _, err := h.setup()
	require.NoError(t, err)
	assert.Len(t, h.issued, 2, "29 days before its end the certificate is issued again")
	assert.True(t, again.Caller.NotAfter.After(first.Caller.NotAfter))
	assert.Equal(t, again.Caller.NotAfter, h.callerCert().NotAfter)
}

func TestSetup_IssuesTheCallerAgainWhereItsCertificateIsNotTheSignersOrNotItsKeys(t *testing.T) {
	for name, spoil := range map[string]func(h *host, c singlehost.Caller){
		"another authority's": func(h *host, c singlehost.Caller) {
			other := newAuthority(h.t, "other")
			kb, _ := pem.Decode([]byte(h.read(c.Key)))
			key, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
			require.NoError(h.t, err)
			cert := other.issue(h.t, "garam", identity.RoleCaller, key.(*ecdsa.PrivateKey).Public(), h.now.Add(80*24*time.Hour), x509.ExtKeyUsageClientAuth)
			h.write(c.Certificate, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})), 0o644)
		},
		"another key's": func(h *host, c singlehost.Caller) {
			key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
			require.NoError(h.t, err)
			der, err := x509.MarshalPKCS8PrivateKey(key)
			require.NoError(h.t, err)
			h.write(c.Key, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), 0o600)
		},
		"gone": func(h *host, c singlehost.Caller) { require.NoError(h.t, os.Remove(h.path(c.Certificate))) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			first, _, err := h.setup()
			require.NoError(t, err)
			spoil(h, first.Caller)
			_, _, err = h.setup()
			require.NoError(t, err)
			assert.Len(t, h.issued, 2)
			roots := x509.NewCertPool()
			roots.AddCert(h.operator.cert)
			_, err = h.callerCert().Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
			require.NoError(t, err)
		})
	}
}

func TestSetup_ChangesNothingOnAHostWithoutKVM(t *testing.T) {
	h := newHost(t)
	h.miss(hostcheck.KVM, "there is no /dev/kvm")
	h.miss(hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir), "ext4 without verity")
	out, _, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, singlehost.NoKVM, out.State)
	assert.Equal(t, []hostcheck.Result{
		{Condition: hostcheck.KVM, Missing: "there is no /dev/kvm"},
		{Condition: hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir), Missing: "ext4 without verity"},
	}, out.Missing)
	assert.Empty(t, h.calls)
	assert.Zero(t, h.ensured)
	for _, f := range []string{singlehost.Dir, singlehost.Template, singlehost.SignerEnv, singlehost.CallersDir} {
		assert.False(t, h.exists(f), f)
	}
}

func TestSetup_ChangesNothingOnAHostThatMissesAnotherCondition(t *testing.T) {
	h := newHost(t)
	h.miss("IPv4 forwarding, net.ipv4.ip_forward = 1", "reads 0")
	h.miss(hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir), "ext4 without verity")
	out, _, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, singlehost.HostUnfit, out.State)
	assert.Len(t, out.Missing, 2)
	assert.Zero(t, h.ensured, "the image cache is not made on a host that misses something else")
	assert.Empty(t, h.calls)
	assert.False(t, h.exists(singlehost.Dir))
}

func TestSetup_PutsTheImageCacheOnFSVerityWhereThatIsTheOneConditionMissing(t *testing.T) {
	h := newHost(t)
	h.miss(hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir), "ext4 without verity")
	out, log, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, singlehost.Ready, out.State)
	assert.Equal(t, 1, h.ensured)
	assert.Contains(t, log, "made the image cache of 64 GiB")
}

func TestSetup_RefusesAUnitsFileItDidNotWrite(t *testing.T) {
	h := newHost(t)
	h.write(singlehost.HostdEnv, "MVM_HOSTD_ARGS=--orch-url=https://orch\n", 0o644)
	_, _, err := h.setup()
	require.ErrorContains(t, err, "/etc/mvmd/mvm-hostd.env was not written by setup single-host")
	assert.Equal(t, "MVM_HOSTD_ARGS=--orch-url=https://orch\n", h.read(singlehost.HostdEnv))
	assert.Empty(t, h.calls, "nothing is made or started before the files are setup's")

	// Control: a file setup wrote is replaced, and its unit restarted.
	h.write(singlehost.HostdEnv, "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\nMVM_HOSTD_ARGS=--old\n", 0o644)
	_, _, err = h.setup()
	require.NoError(t, err)
	assert.Contains(t, h.read(singlehost.HostdEnv), "--machine-zone=garam.run")
	assert.Contains(t, h.ran("systemctl"), []string{"restart", "mvm-egress.service", "mvm-hostd.service", "mvm-proxy.service"},
		"hostd, and the proxy and the gateway the refused run never configured")
}

func TestSetup_KeepsAHostFileThatIsThere(t *testing.T) {
	h := newHost(t)
	own := `{"region":"kr-seoul","labels":{"disk":"nvme"}}` + "\n"
	h.write(singlehost.HostFile, own, 0o644)
	_, _, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, own, h.read(singlehost.HostFile), "the operator's region and labels are kept")
}

func TestSetup_KeepsATemplateThatIsThereAndAdmitsItsGateway(t *testing.T) {
	h := newHost(t)
	own := strings.ReplaceAll(shippedTemplate, gateway, "10.88.0.1")
	h.write(singlehost.Template, own, 0o600)
	_, _, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, own, h.read(singlehost.Template))
	assert.Contains(t, h.read(singlehost.HostdEnv), " --machine-gateway=10.88.0.1 --host-file=")

	h.write(singlehost.Template, strings.ReplaceAll(shippedTemplate, `"ipv4_gateway": "`+gateway+`"`, `"ipv6_gateway": "fd00::1"`), 0o600)
	_, _, err = h.setup()
	require.ErrorContains(t, err, "names no network.ipv4_gateway")
}

func TestSetup_TakesTheCertificateTheSignerKeptWhereARunStoppedBeforeRootsPersonFile(t *testing.T) {
	h := newHost(t)
	// The first run stopped after mvm-signer init: the key and the passphrase are there, and the
	// signer holds authorities and root's certificate, but no person file was written.
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	h.write(singlehost.Dir+"/root.key", string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), 0o600)
	h.write(singlehost.Dir+"/passphrase", "the passphrase\n", 0o600)
	rec, err := identity.GenerateRecovery()
	require.NoError(t, err)
	pub, err := rec.Public().MarshalPublic()
	require.NoError(t, err)
	h.write(singlehost.Dir+"/recovery.pub", string(pub), 0o644)
	kept := h.operator.issue(t, "root", identity.RoleRoot, &key.PublicKey, h.now.Add(time.Hour), x509.ExtKeyUsageClientAuth)
	h.write(singlehost.SignerDir+"/root.der", string(kept.Raw), 0o600)
	h.write(singlehost.SignerDir+"/recovery-public.json", "{}", 0o600)

	out, _, err := h.setup()
	require.NoError(t, err)
	assert.Equal(t, singlehost.Ready, out.State)
	root, err := identity.DecryptPerson("the passphrase", []byte(h.read(singlehost.Dir+"/root.person")))
	require.NoError(t, err)
	assert.Equal(t, kept.Raw, root.Cert.Raw, "root's person file holds the certificate the signer kept")
	assert.Equal(t, string(pub), h.read(singlehost.Dir+"/recovery.pub"), "the recovery key the signer was made with is kept")
}

func TestSetup_RefusesASignerItDidNotMake(t *testing.T) {
	h := newHost(t)
	h.write(singlehost.SignerDir+"/recovery-public.json", "{}", 0o600)
	_, _, err := h.setup()
	require.ErrorContains(t, err, "the signer at /var/lib/mvm-signer holds authorities that setup single-host did not make")
	assert.Empty(t, h.ran("runuser"))
	assert.Empty(t, h.ran("systemctl"))
}

func TestSetup_NamesThePackageOfAFileItNeeds(t *testing.T) {
	for _, pkg := range []string{"mvm-signer", "mvm-proxy"} {
		h := newHost(t)
		require.NoError(t, os.Remove(h.path("/usr/bin/"+pkg)))
		_, _, err := h.setup()
		require.ErrorContains(t, err, "/usr/bin/"+pkg+" is missing: install the "+pkg+" package")
		assert.Empty(t, h.calls)
	}
}

func TestSetup_FailsWhereTheMachineAPINeverAnswers(t *testing.T) {
	h := newHost(t)
	h.probeErr = errors.New("connection refused")
	_, _, err := h.setup()
	require.ErrorContains(t, err, "the Machine API at https://127.0.0.1:7600 to answer garam: connection refused; journalctl -u mvmd -u mvm-hostd says why")
	assert.Greater(t, len(h.probed), 1, "it asks again until the wait ends")
}

func TestSetup_RefusesACallerThatIsNoCallerName(t *testing.T) {
	h := newHost(t)
	sh := singlehost.Host{Root: h.root, Check: h.check, Commands: h}
	_, err := sh.Setup(context.Background(), singlehost.Options{Caller: "Garam", User: "alice"})
	require.ErrorContains(t, err, `the caller "Garam" is not a caller name`)
	assert.Empty(t, h.calls)
}

func TestReport_WritesOneLineOfJSONAndTheExitCodeOfEachEnd(t *testing.T) {
	notAfter := time.Date(2027, 3, 11, 16, 0, 0, 0, time.FixedZone("KST", 9*3600))
	missing := []hostcheck.Result{{Condition: hostcheck.KVM, Missing: "there is no /dev/kvm"}}
	for _, c := range []struct {
		name string
		out  singlehost.Outcome
		err  error
		code int
		want string
	}{
		{"ready", singlehost.Outcome{State: singlehost.Ready, Caller: singlehost.Caller{Name: "garam", MachineAPI: singlehost.MachineAPI, Certificate: "/c", Key: "/k", CA: "/a", NotAfter: notAfter, Proxy: singlehost.ProxyAddr, ProxyCA: "/p", GatewayKey: "/g"}}, nil, 0,
			`{"state":"ready","machineApi":"https://127.0.0.1:7600","zone":"garam.run","caller":"garam","certificate":"/c","key":"/k","ca":"/a","notAfter":"2027-03-11T07:00:00Z","proxy":"127.0.0.1:7643","proxyCa":"/p","gatewayKey":"/g"}`},
		{"no-kvm", singlehost.Outcome{State: singlehost.NoKVM, Missing: missing}, nil, 3,
			`{"state":"no-kvm","missing":[{"condition":"/dev/kvm (KVM with VT-x or AMD-V)","missing":"there is no /dev/kvm"}]}`},
		{"host-unfit", singlehost.Outcome{State: singlehost.HostUnfit, Missing: []hostcheck.Result{{Condition: "WireGuard", Missing: "load wireguard"}}}, nil, 4,
			`{"state":"host-unfit","missing":[{"condition":"WireGuard","missing":"load wireguard"}]}`},
		{"failed", singlehost.Outcome{}, errors.New("the signer refused"), 1, `{"state":"failed","error":"the signer refused"}`},
	} {
		var b bytes.Buffer
		assert.Equal(t, c.code, singlehost.Report(&b, c.out, c.err), c.name)
		assert.Equal(t, c.want+"\n", b.String(), c.name)
	}
}

const chTemplate = `{
  "driver": "cloud-hypervisor",
  "state_dir": "/var/lib/mvmd",
  "network": {"ipv4_prefix": "10.77.0.0/24", "ipv4_gateway": "` + gateway + `"}
}
`

func (h *host) hostDirOptions(root string) singlehost.Options {
	return singlehost.Options{Caller: "garam", User: "alice", ImageCacheBytes: 64 << 30, HostDirectoryRoot: root}
}

func TestSetup_PutsTheHostDirectoryRootInATemplateOfTheCloudHypervisorDriverOnce(t *testing.T) {
	h := newHost(t)
	h.write(singlehost.Template, chTemplate, 0o644)
	h.write("/usr/lib/virtiofsd", "packaged", 0o755)
	h.write("/srv/share/x", "", 0o644)
	_, _, err := h.setupWith(h.hostDirOptions("/srv/share"))
	require.NoError(t, err)
	got := h.read(singlehost.Template)
	assert.Contains(t, got, `"host_directory": {"root": "/srv/share", "virtiofsd": "/usr/lib/virtiofsd"},`)
	assert.Equal(t, 1, strings.Count(got, "host_directory"))
	assert.True(t, restarts(h, "mvmd.service"), "mvmd reads the template again")

	h.calls = nil
	_, _, err = h.setupWith(h.hostDirOptions("/srv/share"))
	require.NoError(t, err)
	assert.Equal(t, got, h.read(singlehost.Template), "a run again changes nothing")
	assert.False(t, restarts(h, "mvmd.service"))
}

// restarts reports whether setup restarted unit.
func restarts(h *host, unit string) bool {
	for _, c := range h.ran("systemctl") {
		if c[0] == "restart" && slices.Contains(c, unit) {
			return true
		}
	}
	return false
}

func TestSetup_RefusesAHostDirectoryRootItCannotGive(t *testing.T) {
	for name, tc := range map[string]struct {
		template, root, want string
		virtiofsd            bool
	}{
		"the firecracker driver":      {shippedTemplate, "/srv/share", "cloud-hypervisor driver", true},
		"no virtiofsd":                {chTemplate, "/srv/share", "virtiofsd is missing", false},
		"the root /":                  {chTemplate, "/", "other than /", true},
		"a relative root":             {chTemplate, "share", "absolute", true},
		"a root that is no directory": {chTemplate, "/srv/nowhere", "not a directory", true},
		"another root": {strings.Replace(chTemplate, "{\n", "{\n  \"host_directory\": {\"root\": \"/srv/other\", \"virtiofsd\": \"/usr/lib/virtiofsd\"},\n", 1),
			"/srv/share", "already names host_directory.root", true},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHost(t)
			h.write(singlehost.Template, tc.template, 0o644)
			h.write("/srv/share/x", "", 0o644)
			if tc.virtiofsd {
				h.write("/usr/lib/virtiofsd", "packaged", 0o755)
			}
			_, _, err := h.setupWith(h.hostDirOptions(tc.root))
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.template, h.read(singlehost.Template), "the template is left as it was")
		})
	}
}
