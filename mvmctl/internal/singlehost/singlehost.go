// Package singlehost turns a host with the packages installed into a single host of naru in one
// run that is safe to repeat (ADR 0089): it checks the conditions naru runs under, puts mvmd's
// image cache on fs-verity where it needs to, makes the signer's root and starts the signer, mvmd,
// the egress gateway with a gateway key of its own, hostd in single-host mode and mvm-proxy on the
// loopback, and issues a caller of the Machine API its certificate (ADR 0108) and the gateway
// key's public half (ADR 0113).
package singlehost

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/garamsh/mvmd/lib/atomicfile"
	"github.com/garamsh/mvmd/lib/identity"
	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/mvmd/mvmctl/internal/hostcheck"
	"github.com/garamsh/mvmd/mvmctl/internal/system"
)

// The paths and addresses a single host is set up with, each on the host's file tree.
const (
	// Zone is the zone of the Machines' stable names (naru ADR 0120).
	Zone = "garam.run"
	// MachineAPI is where hostd serves the Machine API: the host's loopback alone.
	MachineAPI = "https://127.0.0.1:" + wire.MachineAPIPort
	// Dir holds root's person file, its passphrase, the recovery key and the signer's revocation
	// key, root's alone.
	Dir = "/var/lib/mvmctl/single-host"
	// CallersDir holds a directory per caller with its certificate, key and the authority the
	// Machine API's certificate chains to, the caller's user's.
	CallersDir = "/var/lib/mvmctl/callers"
	// SignerDir is the signer's directory, the default of mvm-signer's --dir and its unit's state
	// directory.
	SignerDir = "/var/lib/mvm-signer"
	// SignerNodeDir is where the signer writes the host's certificate, its key and the pool of
	// the APIs' clients, which hostd serves and trusts (naru ADR 0125).
	SignerNodeDir = SignerDir + "/node"
	// SignerSocket is the signer's socket, the default of mvm-signer's --socket.
	SignerSocket = "/run/mvm-signer/signer.sock"
	// SignerEnv and HostdEnv are the units' flags, which setup writes.
	SignerEnv = "/etc/mvmd/mvm-signer.env"
	HostdEnv  = "/etc/mvmd/mvm-hostd.env"
	// HostFile is the host's region and labels, which hostd reads for each Machine it places. Setup
	// writes it, with none, only where it is absent, so the operator's region and labels are kept.
	HostFile = "/etc/mvmd/hostd/host.json"
	// HostdDropIn orders hostd after the signer, whose socket it reads the revocation list from.
	HostdDropIn = "/etc/systemd/system/mvm-hostd.service.d/single-host.conf"
	// Template is mvmd's template, which setup writes once from the one the mvmd package ships.
	Template = "/etc/mvmd/mvmd.json.tmpl"
	// ShippedTemplate is the example template the mvmd package installs.
	ShippedTemplate = "/usr/share/mvmd/mvmd.json.tmpl"
	// ProxyAddr is where mvm-proxy terminates TLS for the Machines' stable names: the host's
	// loopback alone, on a port of its own so that a web server of the desktop's on 443 is no
	// conflict (ADR 0108).
	ProxyAddr = "127.0.0.1:" + proxyPort
	// ProxyEnv is mvm-proxy's flags, which setup writes.
	ProxyEnv = "/etc/mvmd/mvm-proxy.env"
	// ZoneCert and ZoneKey are the zone's certificate, *.garam.run from setup's zone authority, and
	// its key, which mvm-proxy serves.
	ZoneCert = "/etc/mvmd/proxy/zone.crt"
	ZoneKey  = "/etc/mvmd/proxy/zone.key"
	// ZoneAuthority is the authority the zone's certificate chains to, which the caller is given;
	// its key is beside it, root's alone.
	ZoneAuthority = Dir + "/zone-ca.crt"
	// EgressEnv is the egress gateway's flags, which setup writes: SLUICE_ARGS of the sluice
	// package's environment file (ADR 0151).
	EgressEnv = "/etc/sluice/sluice.env"
	// GatewayKeysDir is the directory of the private keys sluice opens sealed secrets with, which
	// setup gives sluice as its --keys: root's, in sluice's group (ADR 0113).
	GatewayKeysDir = "/etc/mvmd/egress-keys"
	// GatewayKey is setup's gateway key in GatewayKeysDir, whose public half the caller seals to.
	GatewayKey = GatewayKeysDir + "/single-host.pem"
)

const (
	// hostAPIAddr keeps the host API on the loopback, where the operator's mvmctl reaches it.
	hostAPIAddr = "127.0.0.1:" + wire.HostAPIPort
	// signerHandoff is the signer user's directory init reads root's request from and writes
	// root's certificate to, removed once root's person file is written.
	signerHandoff = "/run/mvm-signer-init"
	signerUser    = "mvm-signer"
	// nodeID is the host ID the signer issues the host's certificate under, which names
	// localhost and 127.0.0.1.
	nodeID = "localhost"
	// marker opens every file setup replaces, and a file without it is not setup's to replace.
	marker = "# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.\n"
	// renewWithin is how close to its end a caller's certificate is issued again.
	renewWithin = 30 * 24 * time.Hour
	// requestTTL is how long root's signed request to the signer is valid.
	requestTTL = 5 * time.Minute
	// proxyPort is the port of ProxyAddr.
	proxyPort = "7643"
	// proxyUser is mvm-proxy's user and group, which reads the zone's key and the routes file.
	proxyUser = "mvm-proxy"
	// zoneAuthorityKey is the zone authority's key.
	zoneAuthorityKey = Dir + "/zone-ca.key"
	// zoneLife is how long the zone authority, and the zone's certificate with it, is valid.
	zoneLife = 10 * 365 * 24 * time.Hour
)

// packaged are the files the packages install that setup needs, each with the package that does.
var packaged = []struct{ file, pkg string }{
	{"/usr/bin/mvmd", "mvmd"}, {ShippedTemplate, "mvmd"}, {"/usr/lib/mvmd/guest/guest.json", "mvm-guest"},
	{"/usr/bin/mvm-hostd", "mvm-hostd"}, {"/usr/bin/mvm-signer", "mvm-signer"}, {"/usr/bin/sluice", "sluice"},
	{"/usr/bin/mvm-proxy", "mvm-proxy"},
}

// State is how a setup ended.
type State string

const (
	// Ready is a single host whose Machine API answers the caller.
	Ready State = "ready"
	// NoKVM is a host without /dev/kvm, where no Machine runs.
	NoKVM State = "no-kvm"
	// HostUnfit is a host with /dev/kvm that misses another condition naru runs under.
	HostUnfit State = "host-unfit"
)

// Outcome is how a setup ended: Ready with the caller's credential, or the conditions the host
// misses.
type Outcome struct {
	State   State
	Missing []hostcheck.Result
	Caller  Caller
}

// Caller is a caller's credential for the Machine API, its paths on the host, where it dials its
// Machines' services, and the gateway key it seals secrets to: Proxy, whose certificate chains to
// ProxyCA, takes the same certificate and key, and GatewayKey is the public half of setup's
// gateway key in PEM.
type Caller struct {
	Name, MachineAPI, Certificate, Key, CA string
	NotAfter                               time.Time
	Proxy, ProxyCA                         string
	GatewayKey                             string
}

// Options are what the operator chooses.
type Options struct {
	// Caller is the caller's name, a lowercase DNS label.
	Caller string
	// User is the login the caller's files are given to.
	User string
	// ImageCacheBytes is the size of the image cache's file system where setup makes one.
	ImageCacheBytes int64
	// HostDirectoryRoot, when set, is the directory below which a Machine may be given one directory
	// of the host (mvmd ADR 0110): setup puts it in mvmd's template as host_directory.root, which
	// needs the template's driver to be cloud-hypervisor.
	HostDirectoryRoot string
}

// ImageCache puts mvmd's image cache on a file system with fs-verity (imagecache.Host).
type ImageCache interface {
	Ensure(ctx context.Context, size int64) (string, error)
}

// Signer is the signer on the host.
type Signer interface {
	Authorities(ctx context.Context) (identity.Authorities, error)
	IssueCaller(ctx context.Context, signed []byte) (identity.Issued, error)
}

// Host is the host being set up.
type Host struct {
	// Root is the host's file tree, / on a real host.
	Root string
	// Check reads the conditions naru runs under (hostcheck.Check).
	Check      func() []hostcheck.Result
	ImageCache ImageCache
	// Commands runs install, runuser, mvm-signer, systemctl and chown.
	Commands system.Commands
	Signer   Signer
	// Probe asks the Machine API as the caller, and fails until it answers.
	Probe func(ctx context.Context, c Caller) error
	// ProxyProbe asks mvm-proxy's health, and fails until it forwards on a table hostd wrote.
	ProxyProbe func(ctx context.Context) error
	// Log receives a line for each step.
	Log io.Writer
	// Now is the clock certificates are judged by; Wait and Poll bound and pace the waits for
	// the signer and the Machine API.
	Now        func() time.Time
	Wait, Poll time.Duration
}

// Setup sets the host up, or finds it set up, and says how it ended. A host that misses a
// condition is an Outcome, not an error, and setup changes nothing on it.
func (h Host) Setup(ctx context.Context, o Options) (Outcome, error) {
	if !identity.IsCallerName(o.Caller) {
		return Outcome{}, fmt.Errorf("the caller %q is not a caller name: a lowercase DNS label", o.Caller)
	}
	if o.User == "" {
		return Outcome{}, errors.New("the caller's files need a user to belong to")
	}
	for _, p := range packaged {
		if _, err := os.Stat(h.path(p.file)); err != nil {
			return Outcome{}, fmt.Errorf("%s is missing: install the %s package: %w", p.file, p.pkg, err)
		}
	}
	if out, done, err := h.conditions(ctx, o.ImageCacheBytes); err != nil || done {
		return out, err
	}
	if err := h.zoneIsSetups(); err != nil {
		return Outcome{}, err
	}
	if _, err := h.readGatewayKey(); err != nil {
		return Outcome{}, err
	}
	gateway, templateChanged, err := h.template(o.HostDirectoryRoot)
	if err != nil {
		return Outcome{}, err
	}
	changed, err := h.unitFiles(gateway)
	if err != nil {
		return Outcome{}, err
	}
	if templateChanged {
		changed["mvmd.service"] = true
	}
	if err := h.root(ctx); err != nil {
		return Outcome{}, err
	}
	zoneCA, err := h.zone(ctx, changed)
	if err != nil {
		return Outcome{}, err
	}
	gatewayKey, err := h.gatewayKey(ctx, changed)
	if err != nil {
		return Outcome{}, err
	}
	if _, err := h.Commands.Run(ctx, "systemctl", "daemon-reload"); err != nil {
		return Outcome{}, err
	}
	if err := h.start(ctx, changed, "mvm-signer.service"); err != nil {
		return Outcome{}, err
	}
	auth, err := h.signerReady(ctx)
	if err != nil {
		return Outcome{}, err
	}
	if err := h.start(ctx, changed, "mvmd.service", "sluice.service", "mvm-hostd.service", "mvm-proxy.service"); err != nil {
		return Outcome{}, err
	}
	caller, err := h.caller(ctx, o, auth, zoneCA, gatewayKey)
	if err != nil {
		return Outcome{}, err
	}
	if err := h.wait(ctx, "the Machine API at "+MachineAPI+" to answer "+o.Caller, func() error { return h.Probe(ctx, caller) }); err != nil {
		return Outcome{}, fmt.Errorf("%w; journalctl -u mvmd -u mvm-hostd says why", err)
	}
	h.logf("the Machine API answers %s at %s", o.Caller, MachineAPI)
	if err := h.wait(ctx, "mvm-proxy at "+wire.ProxyHealthAddr+" to forward on the routes hostd writes", func() error { return h.ProxyProbe(ctx) }); err != nil {
		return Outcome{}, fmt.Errorf("%w; journalctl -u mvm-proxy -u mvm-hostd says why", err)
	}
	h.logf("mvm-proxy forwards the Machines' services at %s for their callers alone", ProxyAddr)
	return Outcome{State: Ready, Caller: caller}, nil
}

// conditions checks the host, and on a host whose one unmet condition is the image cache's puts
// the cache on fs-verity and checks again. done is true for a host that misses a condition.
func (h Host) conditions(ctx context.Context, size int64) (out Outcome, done bool, err error) {
	missing := unmet(h.Check())
	for _, r := range missing {
		if r.Condition == hostcheck.KVM {
			return Outcome{State: NoKVM, Missing: missing}, true, nil
		}
	}
	if len(missing) == 1 && missing[0].Condition == hostcheck.ImageCacheCondition(hostcheck.DefaultStateDir) {
		said, err := h.ImageCache.Ensure(ctx, size)
		if err != nil {
			return Outcome{}, false, err
		}
		h.logf("%s", said)
		missing = unmet(h.Check())
	}
	if len(missing) > 0 {
		return Outcome{State: HostUnfit, Missing: missing}, true, nil
	}
	h.logf("the host meets every condition naru runs under")
	return Outcome{}, false, nil
}

func unmet(results []hostcheck.Result) []hostcheck.Result {
	var out []hostcheck.Result
	for _, r := range results {
		if !r.Met() {
			out = append(out, r)
		}
	}
	return out
}

// gatewayField is the IPv4 gateway of the template's network.
var gatewayField = regexp.MustCompile(`"ipv4_gateway"\s*:\s*"([^"]*)"`)

// template writes mvmd's template from the shipped one where there is none, keeps one that is
// there, puts the host directory root in it where one is asked for, and returns the IPv4 gateway it
// names, which hostd admits to the Machines' services, and whether it changed the file.
func (h Host) template(hostDirectoryRoot string) (netip.Addr, bool, error) {
	file := h.path(Template)
	changed := false
	if _, err := os.Lstat(file); errors.Is(err, fs.ErrNotExist) {
		shipped, err := os.ReadFile(h.path(ShippedTemplate))
		if err != nil {
			return netip.Addr{}, false, err
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			return netip.Addr{}, false, err
		}
		if err := atomicfile.Write(file, shipped, 0o644); err != nil {
			return netip.Addr{}, false, err
		}
		h.logf("wrote %s from %s", Template, ShippedTemplate)
	} else if err != nil {
		return netip.Addr{}, false, err
	} else {
		h.logf("kept %s", Template)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return netip.Addr{}, false, err
	}
	if hostDirectoryRoot != "" {
		withDir, wrote, err := h.hostDirectory(b, hostDirectoryRoot)
		if err != nil {
			return netip.Addr{}, false, err
		}
		if wrote {
			if err := atomicfile.Write(file, withDir, 0o644); err != nil {
				return netip.Addr{}, false, err
			}
			b, changed = withDir, true
			h.logf("put host_directory.root %s in %s", hostDirectoryRoot, Template)
		}
	}
	m := gatewayField.FindSubmatch(b)
	if m == nil {
		return netip.Addr{}, false, fmt.Errorf("%s names no network.ipv4_gateway, which hostd admits to the Machines' services (ADR 0082)", Template)
	}
	gw, err := netip.ParseAddr(string(m[1]))
	if err != nil || !gw.Is4() {
		return netip.Addr{}, false, fmt.Errorf("%s: network.ipv4_gateway %q is not an IPv4 address", Template, m[1])
	}
	return gw, changed, nil
}

// virtiofsdPaths are where a distribution puts virtiofsd, tried in order.
var virtiofsdPaths = []string{"/usr/libexec/virtiofsd", "/usr/lib/virtiofsd", "/usr/lib/qemu/virtiofsd"}

var (
	driverField        = regexp.MustCompile(`"driver"\s*:\s*"([^"]*)"`)
	hostDirectoryField = regexp.MustCompile(`"host_directory"\s*:\s*\{[^}]*"root"\s*:\s*("(?:[^"\\]|\\.)*")`)
)

// hostDirectory returns the template with host_directory.root set to root, and whether that changed
// it. It refuses a root that is not an absolute clean path other than /, a template whose driver is
// not cloud-hypervisor, the only one whose VMM has virtio-fs, a host without virtiofsd, and a
// template that names another root: the operator's own is not setup's to replace.
func (h Host) hostDirectory(tmpl []byte, root string) ([]byte, bool, error) {
	if !path.IsAbs(root) || path.Clean(root) != root || root == "/" {
		return nil, false, fmt.Errorf("--host-directory-root %q is not an absolute, clean path other than /", root)
	}
	if st, err := os.Stat(h.path(root)); err != nil || !st.IsDir() {
		return nil, false, fmt.Errorf("--host-directory-root %s is not a directory of this host", root)
	}
	if m := driverField.FindSubmatch(tmpl); m == nil || string(m[1]) != "cloud-hypervisor" {
		return nil, false, fmt.Errorf("%s does not run the cloud-hypervisor driver, the only one whose VMM shares a directory: set it as install.md says, then run this again", Template)
	}
	if m := hostDirectoryField.FindSubmatch(tmpl); m != nil {
		var have string
		if err := json.Unmarshal(m[1], &have); err != nil || have != root {
			return nil, false, fmt.Errorf("%s already names host_directory.root %s: change it there if it is to be %s", Template, m[1], root)
		}
		return tmpl, false, nil
	}
	if bytes.Contains(tmpl, []byte(`"host_directory"`)) {
		return nil, false, fmt.Errorf("%s has a host_directory setup cannot read: set its root to %s there", Template, root)
	}
	var daemon string
	for _, p := range virtiofsdPaths {
		if _, err := os.Stat(h.path(p)); err == nil {
			daemon = p
			break
		}
	}
	if daemon == "" {
		return nil, false, fmt.Errorf("virtiofsd is missing, at none of %s: install it (the virtiofsd or qemu package of the distribution)", strings.Join(virtiofsdPaths, ", "))
	}
	i := bytes.IndexByte(tmpl, '{')
	if i < 0 {
		return nil, false, fmt.Errorf("%s holds no object to put host_directory in", Template)
	}
	r, _ := json.Marshal(root)
	d, _ := json.Marshal(daemon)
	block := fmt.Sprintf("\n  \"host_directory\": {\"root\": %s, \"virtiofsd\": %s},", r, d)
	return append(append(append([]byte{}, tmpl[:i+1]...), block...), tmpl[i+1:]...), true, nil
}

// root makes the signer's authorities and root's person file, unless root's person file is there.
// A run that a crash stopped in between is finished by the next: the key and the passphrase are
// kept until the person file is written, and mvm-signer init gives the certificate it issued.
func (h Host) root(ctx context.Context) error {
	dir := h.path(Dir)
	person := filepath.Join(dir, "root.person")
	if _, err := os.Stat(person); err == nil {
		if _, err := os.Stat(filepath.Join(dir, "revocation.pub")); err != nil {
			return fmt.Errorf("%s is there without the signer's revocation key: %w", path.Join(Dir, "root.person"), err)
		}
		h.logf("kept root's person file %s", path.Join(Dir, "root.person"))
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	pass, err := h.passphrase(filepath.Join(dir, "passphrase"))
	if err != nil {
		return err
	}
	_, err = os.Stat(h.path(SignerDir + "/recovery-public.json"))
	initialised := err == nil
	key, err := h.rootKey(filepath.Join(dir, "root.key"), initialised)
	if err != nil {
		return err
	}
	if !initialised {
		if err := writeRecovery(dir, pass); err != nil {
			return err
		}
	}
	cert, revocation, err := h.signerInit(ctx, key, filepath.Join(dir, "recovery.pub"))
	if err != nil {
		return err
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return fmt.Errorf("the signer's root certificate is not for %s: the signer at %s was made from another request", path.Join(Dir, "root.key"), SignerDir)
	}
	if err := atomicfile.Write(filepath.Join(dir, "revocation.pub"), revocation, 0o644); err != nil {
		return err
	}
	enc, err := identity.EncryptPerson(pass, identity.Person{Key: key, Cert: cert})
	if err != nil {
		return err
	}
	if err := atomicfile.Write(person, enc, 0o600); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(dir, "root.key")); err != nil {
		return err
	}
	if err := os.RemoveAll(h.path(signerHandoff)); err != nil {
		return err
	}
	h.logf("made the signer's authorities and root's person file %s", path.Join(Dir, "root.person"))
	return nil
}

// passphrase returns the passphrase root's person file and the recovery key are encrypted under,
// made once.
func (h Host) passphrase(file string) (string, error) {
	if b, err := os.ReadFile(file); err == nil {
		return strings.TrimSpace(string(b)), nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", err
	}
	pass := hex.EncodeToString(secret)
	return pass, atomicfile.Write(file, []byte(pass+"\n"), 0o600)
}

// rootKey returns root's key, made once. A signer with authorities and no key here was made by
// someone else, and setup does not take it over.
func (h Host) rootKey(file string, initialised bool) (*ecdsa.PrivateKey, error) {
	b, err := os.ReadFile(file)
	if err == nil {
		block, _ := pem.Decode(b)
		if block == nil {
			return nil, fmt.Errorf("%s holds no PEM key", file)
		}
		k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		key, ok := k.(*ecdsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("%s holds no ECDSA key", file)
		}
		return key, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if initialised {
		return nil, fmt.Errorf("the signer at %s holds authorities that setup single-host did not make, and %s holds no root person file: set this host up by hand (docs/operations/install.md), or move %s away to start a new signer", SignerDir, Dir, SignerDir)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, err
	}
	return key, atomicfile.Write(file, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
}

// writeRecovery writes the recovery key, encrypted under pass, and its public half, unless both
// are there.
func writeRecovery(dir, pass string) error {
	keyFile, pubFile := filepath.Join(dir, "recovery.key"), filepath.Join(dir, "recovery.pub")
	_, kerr := os.Stat(keyFile)
	_, perr := os.Stat(pubFile)
	if kerr == nil && perr == nil {
		return nil
	}
	rec, err := identity.GenerateRecovery()
	if err != nil {
		return err
	}
	enc, err := rec.Encrypt(pass)
	if err != nil {
		return err
	}
	pub, err := rec.Public().MarshalPublic()
	if err != nil {
		return err
	}
	if err := atomicfile.Write(keyFile, enc, 0o600); err != nil {
		return err
	}
	return atomicfile.Write(pubFile, pub, 0o644)
}

// signerInit runs mvm-signer init as the signer's user over root's request, and returns root's
// certificate and the revocation key's public half it wrote. On a signer that has authorities
// init gives the certificate it issued.
func (h Host) signerInit(ctx context.Context, key *ecdsa.PrivateKey, recoveryPub string) (*x509.Certificate, []byte, error) {
	for _, d := range []string{SignerDir, signerHandoff} {
		if _, err := h.Commands.Run(ctx, "install", "-d", "-o", signerUser, "-g", signerUser, "-m", "0700", h.path(d)); err != nil {
			return nil, nil, err
		}
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "root"}}, key)
	if err != nil {
		return nil, nil, err
	}
	pub, err := os.ReadFile(recoveryPub)
	if err != nil {
		return nil, nil, err
	}
	in := func(name string) string { return h.path(signerHandoff + "/" + name) }
	if err := os.WriteFile(in("root.csr"), csr, 0o644); err != nil {
		return nil, nil, err
	}
	if err := os.WriteFile(in("recovery.pub"), pub, 0o644); err != nil {
		return nil, nil, err
	}
	if _, err := h.Commands.Run(ctx, "runuser", "-u", signerUser, "--", "mvm-signer", "init", "--dir", h.path(SignerDir),
		"--recovery-public", in("recovery.pub"), "--root-csr", in("root.csr"), "--root-cert", in("root.crt"), "--revocation-public-key", in("revocation.pub")); err != nil {
		return nil, nil, err
	}
	b, err := os.ReadFile(in("root.crt"))
	if err != nil {
		return nil, nil, err
	}
	if block, _ := pem.Decode(b); block != nil {
		b = block.Bytes
	}
	cert, err := x509.ParseCertificate(b)
	if err != nil {
		return nil, nil, fmt.Errorf("the root certificate mvm-signer init wrote: %w", err)
	}
	revocation, err := os.ReadFile(in("revocation.pub"))
	if err != nil {
		return nil, nil, err
	}
	return cert, revocation, nil
}

// unitFiles writes the units' flags and hostd's drop-in, and returns the units whose file it
// replaced or wrote, which start restarts.
func (h Host) unitFiles(gateway netip.Addr) (map[string]bool, error) {
	hostd := []string{
		"--listen=" + hostAPIAddr,
		"--cert=" + SignerNodeDir + "/tls.crt", "--key=" + SignerNodeDir + "/tls.key", "--client-ca=" + SignerNodeDir + "/client-ca.crt", "--signer-pair",
		"--revocation-public-key=" + Dir + "/revocation.pub", "--revocation-signer-socket=" + SignerSocket,
		"--machine-zone=" + Zone, "--machine-api-addr=127.0.0.1:" + wire.MachineAPIPort,
		"--machine-gateway=" + gateway.String(), "--host-file=" + HostFile,
		"--proxy-health-addr=" + wire.ProxyHealthAddr, "--proxy-tls-port=" + proxyPort, "--machine-caller-only",
	}
	proxy := []string{
		"--listen=" + ProxyAddr, "--cert=" + ZoneCert, "--key=" + ZoneKey,
		"--routes-file=" + wire.ProxyRoutesFile, "--revision-file=" + wire.ProxyRevisionFile, "--health-addr=" + wire.ProxyHealthAddr,
	}
	files := []struct{ path, content, unit string }{
		{SignerEnv, "MVM_SIGNER_ARGS=--node-id=" + nodeID + " --node-name=127.0.0.1 --node-dir=" + SignerNodeDir + "\n", "mvm-signer.service"},
		{HostdEnv, "MVM_HOSTD_ARGS=" + strings.Join(hostd, " ") + "\n", "mvm-hostd.service"},
		{HostdDropIn, "[Unit]\nWants=mvm-signer.service\nAfter=mvm-signer.service\n", "mvm-hostd.service"},
		{ProxyEnv, "MVM_PROXY_ARGS=" + strings.Join(proxy, " ") + "\n", "mvm-proxy.service"},
		{EgressEnv, "SLUICE_ARGS=--keys=" + GatewayKeysDir + "\n", "sluice.service"},
	}
	changed := map[string]bool{}
	if wrote, err := h.create(HostFile, "{\"labels\":{}}\n"); err != nil {
		return nil, err
	} else if wrote {
		h.logf("wrote %s", HostFile)
	}
	for _, f := range files {
		wrote, err := h.replace(f.path, marker+f.content)
		if err != nil {
			return nil, err
		}
		if wrote {
			changed[f.unit] = true
			h.logf("wrote %s", f.path)
		}
	}
	return changed, nil
}

// create writes content to file unless file exists, whatever it holds.
func (h Host) create(file, content string) (bool, error) {
	p := h.path(file)
	switch _, err := os.Lstat(p); {
	case err == nil:
		return false, nil
	case !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	return true, atomicfile.Write(p, []byte(content), 0o644)
}

// replace writes content to file unless file holds it already, and refuses a file that is not
// setup's, one without the marker. It reports whether it wrote.
func (h Host) replace(file, content string) (bool, error) {
	p := h.path(file)
	old, err := os.ReadFile(p)
	switch {
	case err == nil && string(old) == content:
		return false, nil
	case err == nil && !bytes.HasPrefix(old, []byte(marker)):
		return false, fmt.Errorf("%s was not written by setup single-host: move it away and run this again to have it written", file)
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false, err
	}
	return true, atomicfile.Write(p, []byte(content), 0o644)
}

// start enables units and starts them, or restarts each whose file setup wrote.
func (h Host) start(ctx context.Context, changed map[string]bool, units ...string) error {
	var restart []string
	for _, u := range units {
		if changed[u] {
			restart = append(restart, u)
		}
	}
	if _, err := h.Commands.Run(ctx, "systemctl", append([]string{"enable", "--now"}, units...)...); err != nil {
		return err
	}
	if len(restart) > 0 {
		if _, err := h.Commands.Run(ctx, "systemctl", append([]string{"restart"}, restart...)...); err != nil {
			return err
		}
	}
	h.logf("enabled and started %s", strings.Join(units, ", "))
	return nil
}

// signerReady waits until the signer answers and has written the host's certificate, and
// returns its authorities.
func (h Host) signerReady(ctx context.Context) (identity.Authorities, error) {
	var auth identity.Authorities
	err := h.wait(ctx, "the signer to answer on "+SignerSocket+" and write the host's certificate to "+SignerNodeDir, func() error {
		for _, f := range []string{"tls.crt", "tls.key", "client-ca.crt"} {
			if _, err := os.Stat(h.path(SignerNodeDir + "/" + f)); err != nil {
				return err
			}
		}
		var err error
		auth, err = h.Signer.Authorities(ctx)
		return err
	})
	if err != nil {
		return identity.Authorities{}, fmt.Errorf("%w; journalctl -u mvm-signer says why", err)
	}
	return auth, nil
}

// caller leaves the caller's certificate, key, the host authority, the zone authority and the
// gateway key's public half gatewayKey in the caller's directory, issuing a certificate where there
// is none the signer's operator authority issued for the name that is valid beyond renewWithin, and
// gives the directory to the caller's user.
func (h Host) caller(ctx context.Context, o Options, auth identity.Authorities, zoneCA *x509.Certificate, gatewayKey []byte) (Caller, error) {
	dir := path.Join(CallersDir, o.Caller)
	c := Caller{Name: o.Caller, MachineAPI: MachineAPI, Certificate: dir + "/tls.crt", Key: dir + "/tls.key", CA: dir + "/ca.crt", Proxy: ProxyAddr, ProxyCA: dir + "/proxy-ca.crt",
		GatewayKey: dir + "/gateway-key.pem"}
	if err := os.MkdirAll(h.path(CallersDir), 0o755); err != nil {
		return Caller{}, err
	}
	if err := os.MkdirAll(h.path(dir), 0o700); err != nil {
		return Caller{}, err
	}
	if err := os.Chmod(h.path(dir), 0o700); err != nil {
		return Caller{}, err
	}
	operator, err := x509.ParseCertificate(auth.Operator)
	if err != nil {
		return Caller{}, fmt.Errorf("the signer's operator authority: %w", err)
	}
	if notAfter, ok := h.validCaller(c, operator); ok {
		c.NotAfter = notAfter
		h.logf("kept %s's certificate %s, valid until %s", o.Caller, c.Certificate, notAfter.Format(time.RFC3339))
	} else if c.NotAfter, err = h.issueCaller(ctx, c); err != nil {
		return Caller{}, err
	}
	pub, err := gatewayKeyPEM(gatewayKey)
	if err != nil {
		return Caller{}, fmt.Errorf("the gateway key's public half: %w", err)
	}
	files := map[string][]byte{
		c.CA:         pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: auth.Host}),
		c.ProxyCA:    pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: zoneCA.Raw}),
		c.GatewayKey: pub,
	}
	for file, b := range files {
		if old, err := os.ReadFile(h.path(file)); err != nil || !bytes.Equal(old, b) {
			if err := atomicfile.Write(h.path(file), b, 0o644); err != nil {
				return Caller{}, err
			}
		}
	}
	if _, err := h.Commands.Run(ctx, "chown", "-R", o.User+":", h.path(dir)); err != nil {
		return Caller{}, err
	}
	return c, nil
}

// validCaller reports whether the caller's certificate and key are there, match, name the caller,
// chain to operator and stay valid beyond renewWithin.
func (h Host) validCaller(c Caller, operator *x509.Certificate) (time.Time, bool) {
	certPEM, err := os.ReadFile(h.path(c.Certificate))
	if err != nil {
		return time.Time{}, false
	}
	keyPEM, err := os.ReadFile(h.path(c.Key))
	if err != nil {
		return time.Time{}, false
	}
	cb, kb := firstBlock(certPEM), firstBlock(keyPEM)
	if cb == nil || kb == nil {
		return time.Time{}, false
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	key, err := x509.ParsePKCS8PrivateKey(kb.Bytes)
	if err != nil {
		return time.Time{}, false
	}
	k, ok := key.(*ecdsa.PrivateKey)
	pub, isECDSA := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !isECDSA || !pub.Equal(&k.PublicKey) || cert.Subject.CommonName != c.Name {
		return time.Time{}, false
	}
	roots := x509.NewCertPool()
	roots.AddCert(operator)
	now := h.Now()
	if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return time.Time{}, false
	}
	return cert.NotAfter, cert.NotAfter.Sub(now) > renewWithin
}

func firstBlock(b []byte) *pem.Block {
	block, _ := pem.Decode(b)
	return block
}

// issueCaller has the signer issue the caller a certificate for a new key, as root, and writes
// both, the key first.
func (h Host) issueCaller(ctx context.Context, c Caller) (time.Time, error) {
	data, err := os.ReadFile(h.path(Dir + "/root.person"))
	if err != nil {
		return time.Time{}, err
	}
	pass, err := os.ReadFile(h.path(Dir + "/passphrase"))
	if err != nil {
		return time.Time{}, err
	}
	root, err := identity.DecryptPerson(strings.TrimSpace(string(pass)), data)
	if err != nil {
		return time.Time{}, fmt.Errorf("open root's person file: %w", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return time.Time{}, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: c.Name}}, key)
	if err != nil {
		return time.Time{}, err
	}
	signed, err := identity.SignRequest(identity.ActionIssueCaller, identity.CallerRequest{Name: c.Name, Days: identity.MaxCallerDays, CSR: csr}, h.Now().Add(requestTTL), root.Key, root.Cert)
	if err != nil {
		return time.Time{}, err
	}
	issued, err := h.Signer.IssueCaller(ctx, signed)
	if err != nil {
		return time.Time{}, fmt.Errorf("issue %s's certificate: %w", c.Name, err)
	}
	cert, err := x509.ParseCertificate(issued.Certificate)
	if err != nil {
		return time.Time{}, fmt.Errorf("the signer's certificate: %w", err)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); cert.Subject.CommonName != c.Name || !ok || !pub.Equal(&key.PublicKey) {
		return time.Time{}, fmt.Errorf("the signer's certificate is not %s's for this key; nothing was written", c.Name)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return time.Time{}, err
	}
	if err := atomicfile.Write(h.path(c.Key), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		return time.Time{}, err
	}
	if err := atomicfile.Write(h.path(c.Certificate), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: issued.Certificate}), 0o644); err != nil {
		return time.Time{}, err
	}
	h.logf("issued %s a certificate, serial %s, valid until %s: %s", c.Name, issued.Serial, cert.NotAfter.Format(time.RFC3339), c.Certificate)
	return cert.NotAfter, nil
}

// wait calls try every Poll until it succeeds or Wait has passed.
func (h Host) wait(ctx context.Context, what string, try func() error) error {
	ctx, cancel := context.WithTimeout(ctx, h.Wait)
	defer cancel()
	for {
		err := try()
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waited %s for %s: %w", h.Wait, what, err)
		case <-time.After(h.Poll):
		}
	}
}

func (h Host) path(p string) string { return filepath.Join(h.Root, p) }

func (h Host) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(h.Log, "mvmctl: "+format+"\n", args...)
}

// The exit codes of mvmctl setup single-host besides 0, Ready, and 1, a setup that failed, which
// a caller tells apart to go on without mvmd (ADR 0089).
const (
	ExitNoKVM     = 3
	ExitHostUnfit = 4
)

// report is the one JSON object setup writes to standard output.
type report struct {
	State       string    `json:"state"`
	Error       string    `json:"error,omitempty"`
	Missing     []missing `json:"missing,omitempty"`
	MachineAPI  string    `json:"machineApi,omitempty"`
	Zone        string    `json:"zone,omitempty"`
	Caller      string    `json:"caller,omitempty"`
	Certificate string    `json:"certificate,omitempty"`
	Key         string    `json:"key,omitempty"`
	CA          string    `json:"ca,omitempty"`
	NotAfter    string    `json:"notAfter,omitempty"`
	Proxy       string    `json:"proxy,omitempty"`
	ProxyCA     string    `json:"proxyCa,omitempty"`
	GatewayKey  string    `json:"gatewayKey,omitempty"`
}

type missing struct {
	Condition string `json:"condition"`
	Missing   string `json:"missing"`
}

// Report writes how a setup ended to w as one line of JSON, and returns the exit code: 0 Ready,
// ExitNoKVM, ExitHostUnfit, and 1 for err, whose state is failed.
func Report(w io.Writer, out Outcome, err error) int {
	r, code := report{State: string(out.State)}, 0
	switch {
	case err != nil:
		r, code = report{State: "failed", Error: err.Error()}, 1
	case out.State == Ready:
		c := out.Caller
		r = report{State: string(Ready), MachineAPI: c.MachineAPI, Zone: Zone, Caller: c.Name, Certificate: c.Certificate, Key: c.Key, CA: c.CA,
			NotAfter: c.NotAfter.UTC().Format(time.RFC3339), Proxy: c.Proxy, ProxyCA: c.ProxyCA, GatewayKey: c.GatewayKey}
	case out.State == NoKVM:
		code = ExitNoKVM
	default:
		code = ExitHostUnfit
	}
	for _, m := range out.Missing {
		r.Missing = append(r.Missing, missing{Condition: m.Condition, Missing: m.Missing})
	}
	b, _ := json.Marshal(r)
	_, _ = w.Write(append(b, '\n'))
	return code
}
