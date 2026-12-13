//go:build qemu_real

package fleet_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/wire"
	"github.com/garamsh/mvmd/tooling/qemu/internal/distro"
	"github.com/garamsh/mvmd/tooling/qemu/internal/fixture"
)

// The fleet is the control hosts and the hosts of a scenario (docs/architecture/structure.md):
// hosts 1..controls run mvm-signer and mvm-orchd, the hosts after them mvmd and mvm-hostd, and every
// host is on the QEMU multicast network at 10.78.0.<n>. The harness does what an operator does with
// the install guide: it writes each daemon's flags in /etc/mvmd/<unit>.env and its files under
// /etc/mvmd, and enables the units. The keys are throwaway ones the test makes with mvmctl; the
// signer is bootstrapped with `mvm-signer init` and reached through its socket, which the harness
// forwards over SSH (ADR 0145, ADR 0091); the hosts enroll with an enrollment key and are admitted
// with the pairing code their journal shows. With fleetOpts.cluster the control hosts are instead
// the members of a new cluster, each running all of them, as docs/operations/new-cluster.md has it.

// The ports of the fleet's services.
const (
	orchPort       = "7500"
	orchPeerPort   = "7501"
	orchClientPort = "7502"
	signerPeerPort = "7601"
	hostPort       = "7443"
)

// The metrics ports of mvm-hostd, mvm-orchd and mvm-signer, which listen on the harness NIC.
const (
	hostdMetricsPort  = "9101"
	orchdMetricsPort  = "9102"
	signerMetricsPort = "9103"
)

// proxyTLSPort is mvm-proxy's TLS listener, which a proxy exposure's 443 is redirected to, and
// proxyZone the zone its wildcard pair is for.
const (
	proxyTLSPort = "8443"
	proxyZone    = "m.naru94.example"
)

// managementPrefix is the fleet network, every host's --management-prefix.
const managementPrefix = "10.78.0.0/24"

// The paths on a host.
const (
	signerDir    = "/var/lib/naru/signer"
	signerSocket = "/run/mvm-signer/signer.sock"
	// signerOut is where the signer's setup commands write what the harness reads back, the signer's.
	signerOut = "/var/lib/naru/signer-setup"
	// signerEtc holds what the operator gives a replica signer to join, and the bootstrap's inputs.
	signerEtc = "/etc/mvmd/signer"
	orchEtc   = "/etc/mvmd/orch"
	hostdEtc  = "/etc/mvmd/hostd"
	proxyEtc  = "/etc/mvmd/proxy"
	inputsBin = distro.InputsMount + "/bin"
)

// defaultHostMiB is a host's memory with no microVM's.
const defaultHostMiB = 2048

type fleetOpts struct {
	controls, hosts int
	// vmMiB and vmCPUs are what each host gives its microVMs beyond its own: added to its memory, and
	// its CPUs when set.
	vmMiB  int
	vmCPUs int
	// capture records each host's fleet NIC.
	capture bool
	// orchArgs are flags added to mvm-orchd's on control host i.
	orchArgs func(i int) []string
	// orchJoin has control host 1's orch start alone, its own initial cluster, and the others join it
	// with --join, as a cluster that grows does, in place of one static initial cluster.
	orchJoin bool
	// lan has every host announce the LAN addresses it is leased on its fleet NIC (--lan-interface).
	lan bool
	// proxy, when set, picks the hosts that run mvm-proxy with the zone's pair, its TLS listener on
	// proxyTLSPort, and hostd with the flags that make the host a proxy exposure's candidate.
	proxy func(i int) bool
	// cluster makes the control hosts the members of a new cluster of package hosts, as
	// docs/operations/new-cluster.md has the operator bootstrap one (ADR 0091): each runs the signer,
	// orch and hostd and its Machines, with each unit's flags from mvmctl gen cluster-host over one
	// cluster file, and hostd serves the pair its own signer issues, with no harness authority.
	cluster bool
}

type fleet struct {
	t    *testing.T
	dir  string
	opts fleetOpts
	vms  map[int]*distro.VM

	pass string
	root person
	rec  recovery
	// rootCert is root's first certificate and revPub the revocation key's public half, PEM, as the
	// first signer's `mvm-signer init` wrote them.
	rootCert, revPub string
	// signer is the first signer's socket, forwarded to the test host.
	signer string

	orchCA, orchCAFile, caSHA string
	// orchTrust is what orch and the hosts trust their callers by: the orch, operator and host
	// authorities, as `mvmctl signer ca` prints them.
	orchTrust string
	// hostAuthority is the signer's host authority, PEM.
	hostAuthority string
	// zoneCert and zoneKey are the proxies' wildcard pair, PEM, when fleetOpts.proxy is set.
	zoneCert, zoneKey string
	// forwards are the test host's loopback addresses of each host's forwarded ports.
	forwards map[int]map[string]string
	fmu      sync.Mutex
}

type recovery struct{ key, pub string }

type person struct {
	file   string
	serial string
}

func (f *fleet) controls() []int { return seq(1, f.opts.controls) }
func (f *fleet) hosts() []int    { return seq(f.opts.controls+1, f.opts.controls+f.opts.hosts) }

// machineHosts are the hosts that run Machines: the members of a cluster, else the hosts.
func (f *fleet) machineHosts() []int {
	if f.opts.cluster {
		return f.controls()
	}
	return f.hosts()
}

func seq(from, to int) []int {
	var s []int
	for i := from; i <= to; i++ {
		s = append(s, i)
	}
	return s
}

func nodeIP(i int) string   { return distro.FleetAddress(i) }
func hostName(i int) string { return fmt.Sprintf("node-%d", i) }
func orchName(i int) string { return fmt.Sprintf("orch-%d", i) }

func (f *fleet) node(i int) *distro.VM { return f.vms[i] }

func (f *fleet) must(res result, what string) string {
	f.t.Helper()
	require.NoError(f.t, res.Err, "%s: %s", what, res.Stderr)
	return res.Stdout
}

// sh runs the command as root on host i and fails the test when it fails.
func (f *fleet) sh(i int, command string) string {
	f.t.Helper()
	r := f.node(i).Run(context.Background(), command, nil)
	require.NoError(f.t, r.Err, "%s on %s: %s%s", command, hostName(i), r.Stdout, r.Stderr)
	return r.Stdout
}

// put writes a file on host i, owned by owner ("user[:group]").
func (f *fleet) put(i int, path string, mode os.FileMode, owner, content string) {
	f.t.Helper()
	require.NoError(f.t, f.node(i).WriteFile(context.Background(), path, mode, owner, []byte(content)), "write %s on %s", path, hostName(i))
}

// get reads a file of host i.
func (f *fleet) read(i int, path string) string {
	f.t.Helper()
	b, err := f.node(i).ReadFile(context.Background(), path)
	require.NoError(f.t, err, "read %s on %s", path, hostName(i))
	return string(b)
}

// file writes a file of the test host in the fleet's directory and returns its path.
func (f *fleet) file(name, content string) string {
	p := filepath.Join(f.dir, name)
	require.NoError(f.t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

// forward is the test host's address of addr ("ip:port") as host i reaches it, over its SSH.
func (f *fleet) forwardTo(i int, addr string) string {
	f.fmu.Lock()
	defer f.fmu.Unlock()
	if a, ok := f.forwards[i][addr]; ok {
		return a
	}
	local, err := f.node(i).Forward(addr)
	require.NoError(f.t, err)
	if f.forwards[i] == nil {
		f.forwards[i] = map[string]string{}
	}
	f.forwards[i][addr] = local
	return local
}

// forward is the test host's address of a port host i serves on its harness NIC or loopback.
func (f *fleet) forward(i int, port string) string {
	if port == orchPort {
		return f.forwardTo(i, net.JoinHostPort("127.0.0.1", port))
	}
	return f.forwardTo(i, net.JoinHostPort(distro.HarnessAddress, port))
}

// hostAPI is the test host's address of host i's API, which listens on every address of the host: its
// loopback, which the host keeps when its fleet NIC loses its link.
func (f *fleet) hostAPI(i int) string { return f.forwardTo(i, net.JoinHostPort("127.0.0.1", hostPort)) }

// newFleet boots the hosts, which install the packages, checks each meets the host conditions
// (mvmctl host check, ADR 0143), and bootstraps the first control host's signer.
func newFleet(t *testing.T, o fleetOpts) *fleet {
	t.Helper()
	f := &fleet{t: t, dir: t.TempDir(), opts: o, vms: map[int]*distro.VM{}, forwards: map[int]map[string]string{}}
	if o.proxy != nil {
		f.zoneCert, f.zoneKey = zonePair(t)
	}
	f.boot()
	if o.cluster {
		f.writeClusterFile()
	}
	f.bootstrapSigner()
	f.readOrchCA()
	return f
}

// boot starts every host and waits for its first boot: cloud-init's install of the packages, and
// mvm-host-check.service, which every unit of the packages requires.
func (f *fleet) boot() {
	t := f.t
	mcast := fmt.Sprintf("230.78.0.1:%d", 20000+randPort())
	all := append(f.controls(), f.hosts()...)
	var mu sync.Mutex
	errs := map[int]error{}
	var wg sync.WaitGroup
	for _, i := range all {
		key, err := distro.NewHostKey()
		require.NoError(t, err)
		mem, cpus := defaultHostMiB, 2
		if i > f.opts.controls || f.opts.cluster {
			mem += f.opts.vmMiB + 1024
			if f.opts.vmCPUs > 0 {
				cpus = f.opts.vmCPUs
			}
		}
		vm, err := distro.Start(distro.Spec{
			Seed: distro.Seed{
				Hostname: hostName(i), Index: i, AuthorizedKey: authorizedKey(t), HostKey: key, Packages: append(slices.Clone(packages), debianPackages...),
			},
			Dir: filepath.Join(f.dir, hostName(i)), Image: debian, Inputs: inputsDisk, Mcast: mcast,
			MemoryMiB: mem, CPUs: cpus, Capture: f.opts.capture, Key: sshKey,
		})
		require.NoError(t, err, "start "+hostName(i))
		f.vms[i] = vm
		t.Cleanup(func() {
			if t.Failed() {
				t.Logf("%s's journal:\n%s", vm.Name, vm.Journal(context.Background()))
			}
			vm.Stop()
		})
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), bootTimeout)
			defer cancel()
			err := vm.Provision(ctx)
			if err == nil {
				if r := vm.Run(ctx, "systemctl start mvm-host-check.service", nil); r.Err != nil {
					err = fmt.Errorf("the host check refused the host: %v\n%s", r.Err, vm.Journal(ctx, "mvm-host-check.service"))
				}
			}
			mu.Lock()
			errs[i] = err
			mu.Unlock()
		})
	}
	wg.Wait()
	for _, i := range all {
		require.NoError(t, errs[i], "%s's first boot", hostName(i))
	}
}

func randPort() int {
	b := make([]byte, 2)
	_, _ = rand.Read(b)
	return (int(b[0])<<8 | int(b[1])) % 40000
}

// bootstrapSigner bootstraps the first control host's signer from root's request and the recovery
// key, as `mvm-signer init` does it as the signer's user (docs/operations/naru/first-hosts.md), and
// starts it with its peer listener. It makes root's person file from the certificate init wrote.
func (f *fleet) bootstrapSigner() {
	t := f.t
	secret := make([]byte, 16)
	_, err := rand.Read(secret)
	require.NoError(t, err)
	f.pass = f.file("passphrase", hex.EncodeToString(secret)+"\n")
	key, csr := filepath.Join(f.dir, "root.key"), filepath.Join(f.dir, "root.csr")
	f.must(nrun("operator", "request", "--name", "root", "--key-out", key, "--csr-out", csr), "root's request")
	rec := filepath.Join(f.dir, "recovery")
	f.must(nrun("orch", "init", "--out-dir", rec, "--passphrase-file", f.pass), "the recovery key")
	f.rec = recovery{key: filepath.Join(rec, "recovery.key"), pub: filepath.Join(rec, "recovery.pub")}

	csrPEM, err := os.ReadFile(csr)
	require.NoError(t, err)
	recPub, err := os.ReadFile(f.rec.pub)
	require.NoError(t, err)
	f.put(1, signerEtc+"/root.csr", 0o644, "root", string(csrPEM))
	f.put(1, signerEtc+"/recovery.pub", 0o644, "root", string(recPub))
	f.signerDirs(1)
	f.sh(1, "runuser -u mvm-signer -- mvm-signer init --dir "+signerDir+" --recovery-public "+signerEtc+"/recovery.pub --root-csr "+signerEtc+"/root.csr"+
		" --root-cert "+signerOut+"/root.crt --revocation-public-key "+signerOut+"/revocation.pub")
	f.rootCert, f.revPub = f.read(1, signerOut+"/root.crt"), f.read(1, signerOut+"/revocation.pub")
	f.startSigner(1)

	certFile := f.file("root.crt", f.rootCert)
	f.root = f.personOf("root", key, certFile, parseCert(t, f.rootCert))
	f.signer, err = f.node(1).ForwardUnix(f.dir, signerSocket)
	require.NoError(t, err)
}

// signerDirs makes the signer's directory and the one its setup commands write to, the signer's.
func (f *fleet) signerDirs(i int) {
	f.sh(i, "install -d -o mvm-signer -g mvm-signer -m 0700 "+signerDir+" && install -d -o mvm-signer -g mvm-signer -m 0755 "+signerOut)
}

// startSigner writes the signer's flags on control host i and starts it: its socket, its peer
// listener at the host's address, and its metrics on the harness NIC; a member of a cluster takes
// the flags mvmctl gen cluster-host renders.
func (f *fleet) startSigner(i int) {
	args := []string{
		"--dir=" + signerDir, "--socket=" + signerSocket, "--socket-mode=0660",
		"--peer-listen=" + net.JoinHostPort(nodeIP(i), signerPeerPort), "--peer-name=" + nodeIP(i),
		"--metrics-addr=" + net.JoinHostPort(distro.HarnessAddress, signerMetricsPort),
	}
	if f.opts.cluster {
		f.genUnit(i, "signer")
	} else {
		f.put(i, "/etc/mvmd/mvm-signer.env", 0o644, "root", "MVM_SIGNER_ARGS="+strings.Join(args, " ")+"\n")
	}
	f.sh(i, "systemctl enable --now mvm-signer.service")
	eventually(f.t, hostName(i)+"'s signer listens on its socket", func() bool {
		return f.node(i).Run(context.Background(), "test -S "+signerSocket, nil).Err == nil
	})
}

// viaSigner are the flags of a signer command that reaches the first signer on its socket.
func (f *fleet) viaSigner() []string { return []string{"--socket", f.signer} }

func parseCert(t *testing.T, p string) *x509.Certificate {
	block, _ := pem.Decode([]byte(p))
	require.NotNil(t, block, "a certificate is PEM")
	cert, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	return cert
}

// readOrchCA reads the authorities' certificates from the first signer with `mvmctl signer ca`, on its
// socket, as an operator reads them on the signer's host.
func (f *fleet) readOrchCA() {
	var out string
	eventually(f.t, "the first signer answers `mvmctl signer ca` on its socket", func() bool {
		r := nrun(append([]string{"signer", "ca"}, f.viaSigner()...)...)
		out = r.Stdout
		return r.Err == nil
	})
	// The authorities come in the order orch, operator, host, each after its comment line.
	var certs []*x509.Certificate
	for rest := []byte(out); ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(f.t, err, "an authority's certificate is PEM")
		certs = append(certs, cert)
	}
	require.Len(f.t, certs, 3, "the orch, operator and host authorities")
	enc := func(c *x509.Certificate) string {
		return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
	}
	f.orchCA, f.hostAuthority = enc(certs[0]), enc(certs[2])
	f.orchTrust = f.orchCA + enc(certs[1]) + enc(certs[2])
	f.orchCAFile = f.file("orch-ca.pem", f.orchCA)
	sum := sha256.Sum256(certs[0].RawSubjectPublicKeyInfo)
	f.caSHA = hex.EncodeToString(sum[:])
	only := f.must(nrun(append([]string{"orch", "ca"}, f.viaSigner()...)...), "orch ca")
	require.Equal(f.t, "# orch authority, key SHA-256 "+f.caSHA+"\n"+f.orchCA, only)
}

func (f *fleet) personOf(name, key, certFile string, cert *x509.Certificate) person {
	out := filepath.Join(f.dir, name+".person")
	f.must(nrun("operator", "person", "--key", key, "--cert", certFile, "--passphrase-file", f.pass, "--out", out), "person file of "+name)
	return person{file: out, serial: cert.SerialNumber.Text(16)}
}

// operator has root add an operator of the role, and returns its person file.
func (f *fleet) operator(name, role string) person {
	key, csr, crt := filepath.Join(f.dir, name+".key"), filepath.Join(f.dir, name+".csr"), filepath.Join(f.dir, name+".crt")
	f.must(nrun("operator", "request", "--name", name, "--key-out", key, "--csr-out", csr), name+"'s request")
	f.must(nrun(append([]string{"operator", "add", "--admin", f.root.file, "--passphrase-file", f.pass, "--csr", csr, "--name", name, "--role", role, "--out", crt}, f.viaSigner()...)...), "add "+name)
	b, err := os.ReadFile(crt)
	require.NoError(f.t, err)
	return f.personOf(name, key, crt, parseCert(f.t, string(b)))
}

// hostAs are mvmctl's flags that reach the API of host i as p. The host serves the pair orch had
// the signer issue it, which names the host's ID, so it answers once it is admitted.
func (f *fleet) hostAs(i int, p person) []string {
	return []string{"--identity", p.file, "--passphrase-file", f.pass, "--host-ca", f.hostCAs(), "--endpoint", f.hostAPI(i), "--server-name", hostName(i)}
}

// hostCAs is a file of the test host that holds the signer's host authority, which every host's
// pair is of.
func (f *fleet) hostCAs() string {
	return f.file("host-cas.pem", f.hostAuthority)
}

// joinKey has the signer of replica control host i make its join key, as the signer's user, and
// returns the key as `mvm-signer join-key` prints it, which root authorises.
func (f *fleet) joinKey(i int) string {
	f.signerDirs(i)
	out := f.sh(i, "runuser -u mvm-signer -- mvm-signer join-key --dir "+signerDir+" --out "+signerOut+"/join.pub")
	_, key, ok := strings.Cut(out, "join key (base64, the raw 32 bytes of the public key):\n")
	require.True(f.t, ok, "mvm-signer join-key prints the key: %s", out)
	return strings.TrimSpace(key)
}

// joinSigner has the signer of replica control host i join the first one with root's authorisation,
// then starts it. Its host ID is the host's name, which the authorisation names.
func (f *fleet) joinSigner(i int) {
	jk := f.file(fmt.Sprintf("join-%d.key", i), f.joinKey(i)+"\n")
	out := filepath.Join(f.dir, fmt.Sprintf("authorisation-%d", i))
	f.must(nrun("signer", "authorise-replica", "--admin", f.root.file, "--passphrase-file", f.pass, "--host-id", hostName(i), "--join-key", jk, "--out", out), "authorise "+hostName(i))
	b, err := os.ReadFile(out)
	require.NoError(f.t, err)
	f.put(i, signerEtc+"/peer-ca.pem", 0o644, "root", f.orchCA)
	f.put(i, signerEtc+"/authorisation", 0o644, "root", string(b))
	f.sh(i, "runuser -u mvm-signer -- mvm-signer join --dir "+signerDir+" --host-id "+hostName(i)+
		" --peer https://"+net.JoinHostPort(nodeIP(1), signerPeerPort)+" --peer-ca "+signerEtc+"/peer-ca.pem --authorisation "+signerEtc+"/authorisation")
	f.startSigner(i)
}

// issueOrch has root issue orch's certificate for control host i through the first signer's socket,
// for its name, the host's address and the loopback, which the harness reaches it at.
func (f *fleet) issueOrch(i int) (crt, key string) {
	key, csr, out := filepath.Join(f.dir, orchName(i)+".key"), filepath.Join(f.dir, orchName(i)+".csr"), filepath.Join(f.dir, orchName(i)+".crt")
	f.must(nrun("orch", "csr", "--name", orchName(i), "--dns", orchName(i)+".naru.test", "--ip", "127.0.0.1,"+nodeIP(i),
		"--key-out", key, "--csr-out", csr), "orch's request")
	f.must(nrun(append([]string{"orch", "issue", "--admin", f.root.file, "--passphrase-file", f.pass, "--csr", csr, "--name", orchName(i), "--out", out}, f.viaSigner()...)...), "issue "+orchName(i))
	c, err := os.ReadFile(out)
	require.NoError(f.t, err)
	k, err := os.ReadFile(key)
	require.NoError(f.t, err)
	return string(c), string(k)
}

// orchArgs are mvm-orchd's flags on control host i, with the files runOrch writes (lib/init/config's
// orchService, the flags init gave it). A member of state "new" starts the cluster of the members; one
// of state "existing" joins host 1's member, which adds it and gives it the cluster.
func (f *fleet) orchArgs(i int, members []int, state string) []string {
	args := []string{
		"--name=" + orchName(i), "--data-dir=/var/lib/mvm-orchd/etcd",
		"--peer-url=https://" + net.JoinHostPort(nodeIP(i), orchPeerPort), "--client-url=https://" + net.JoinHostPort(nodeIP(i), orchClientPort),
		"--initial-cluster-state=" + state, "--listen=0.0.0.0:" + orchPort,
		"--cert=" + orchEtc + "/orch.crt", "--key=" + orchEtc + "/orch.key", "--ca=" + orchEtc + "/ca.crt",
		"--signer-socket=" + signerSocket, "--snapshot-dir=/var/lib/mvm-orchd/snapshots",
		"--revocation-public-key=" + orchEtc + "/revocation.pub",
		"--host-client-cert=" + orchEtc + "/orch.crt", "--host-client-key=" + orchEtc + "/orch.key",
		"--host-ca=" + orchEtc + "/host-ca.crt", "--recovery-public-key=" + orchEtc + "/recovery.pub",
		"--metrics-addr=" + net.JoinHostPort(distro.HarnessAddress, orchdMetricsPort),
	}
	if state == "existing" {
		args = append(args, "--join=https://"+net.JoinHostPort(nodeIP(1), orchClientPort))
	} else {
		var cluster []string
		for _, m := range members {
			cluster = append(cluster, orchName(m)+"=https://"+net.JoinHostPort(nodeIP(m), orchPeerPort))
		}
		args = append(args, "--initial-cluster="+strings.Join(cluster, ","))
	}
	if f.opts.orchArgs != nil {
		args = append(args, f.opts.orchArgs(i)...)
	}
	return args
}

// startOrch has the replica signers join the first signer, and starts mvm-orchd on every control
// host as one cluster of the members: of a static initial cluster, or, with fleetOpts.orchJoin, of
// host 1's that the others join.
func (f *fleet) startOrch() {
	members := f.controls()
	for _, i := range members[1:] {
		f.joinSigner(i)
	}
	for _, i := range members {
		switch {
		case !f.opts.orchJoin:
			f.runOrch(i, f.orchArgs(i, members, "new"))
		case i == 1:
			f.runOrch(i, f.orchArgs(i, []int{1}, "new"))
		default:
			f.runOrch(i, f.orchArgs(i, members, "existing"))
		}
	}
	f.awaitOrch(members...)
}

// runOrch has root issue orch's certificate for control host i, writes its files under orchEtc and
// its flags, and starts mvm-orchd.
func (f *fleet) runOrch(i int, args []string) {
	recPub, err := os.ReadFile(f.rec.pub)
	require.NoError(f.t, err)
	crt, key := f.issueOrch(i)
	f.sh(i, "install -d -o root -g mvm-orchd -m 0750 "+orchEtc)
	f.put(i, orchEtc+"/orch.crt", 0o644, "root", crt+f.orchCA)
	f.put(i, orchEtc+"/orch.key", 0o600, "mvm-orchd:mvm-orchd", key)
	f.put(i, orchEtc+"/ca.crt", 0o644, "root", f.orchTrust)
	f.put(i, orchEtc+"/revocation.pub", 0o644, "root", f.revPub)
	f.put(i, orchEtc+"/recovery.pub", 0o644, "root", string(recPub))
	if f.opts.cluster {
		f.put(i, orchEtc+"/host-ca.crt", 0o644, "root", f.hostAuthority)
		f.genUnit(i, "orchd")
	} else {
		f.put(i, orchEtc+"/host-ca.crt", 0o644, "root", f.hostAuthority)
		f.put(i, "/etc/mvmd/mvm-orchd.env", 0o644, "root", "MVM_ORCHD_ARGS="+strings.Join(args, " ")+"\n")
	}
	f.sh(i, "systemctl enable --no-block --now mvm-orchd.service")
}

// awaitOrch waits for the orch of each control host to answer root.
func (f *fleet) awaitOrch(members ...int) {
	var last string
	f.t.Cleanup(func() {
		if f.t.Failed() && last != "" {
			f.t.Log("the last answer of orch: " + last)
		}
	})
	eventually(f.t, "orch answers root on every control host", func() bool {
		for _, i := range members {
			if r := f.orchAs(f.root, i, "host", "pending"); r.Err != nil {
				last = fmt.Sprintf("control host %d: %v: %s", i, r.Err, strings.TrimSpace(r.Stderr))
				return false
			}
		}
		last = ""
		return true
	})
}

var (
	pairingCode = regexp.MustCompile(`waits for admission, pairing code (\S+)`)
	secretLine  = regexp.MustCompile(`(?m)^secret\s+(\S+)`)
)

// mvmdTemplate is the hosts' /etc/mvmd/mvmd.json.tmpl (ADR 0080): the package's example, with the
// Firecracker binary and digest the mvm-vmm-firecracker package names (ADR 0090), a small conversion, the registry's authority from the inputs disk,
// and a Machine prefix of the host's own, 10.77.<i>.0/24, whose traffic to another host's prefix
// keeps its source address for the tunnel's peer. mvmd.service renders it with mvm-guest's guest.json
// and the VMM's vmm.json.
const mvmdTemplate = `{
  "socket": {"path": "/run/mvmd.sock", "mode": "0660"},
  "state_dir": "/var/lib/mvmd",
  "driver": "firecracker",
  "vmm_uid_range": {"first": 100000, "count": 4096},
  "registry": {"ca_file": "@REGISTRY_CA@"},
  "firecracker": {
    "binary": {{json .vmm.firecracker.path}},
    "binary_sha256": {{json .vmm.firecracker.sha256}},
    "kernels": {{json .kernels}},
    "default_kernel": {{json .default_kernel}},
    "initrd": {{json .guest_initrd.path}},
    "initrd_sha256": {{json .guest_initrd.sha256}}
  },
  "conversion": {
    "kernel": {{json (index .kernels .default_kernel).path}},
    "kernel_sha256": {{json (index .kernels .default_kernel).sha256}},
    "initrd": {{json .converter_initrd.path}},
    "initrd_sha256": {{json .converter_initrd.sha256}},
    "converter": "mvmd-converter",
    "vcpus": 2,
    "memory_bytes": 536870912,
    "output_bytes": 268435456,
    "name_set_bytes": 1048576,
    "limit": "5m"
  },
  "disk": {"mkfs": "/usr/sbin/mkfs.ext4"},
  "supervision": {
    "binary": "/usr/libexec/mvmd/mvmd-supervisor",
    "cgroup": "/sys/fs/cgroup/mvmd-supervisors",
    "vmm_cgroup": "/sys/fs/cgroup/mvmd-vmm"
  },
  "network": @NETWORK@,
  "pull_timeout": "4m",
  "boot_timeout": "2m",
  "call_timeout": "5m"
}
`

// machinePrefix is host i's Machine prefix.
func machinePrefix(i int) string { return fmt.Sprintf("10.77.%d.0/24", i) }

func (f *fleet) mvmdTemplate(i int) string {
	network := map[string]any{
		"ipv4_prefix": machinePrefix(i), "ipv4_gateway": fmt.Sprintf("10.77.%d.1", i), "resolvers": []string{fmt.Sprintf("10.77.%d.1", i)},
	}
	var others []string
	for _, h := range f.machineHosts() {
		if h != i {
			others = append(others, machinePrefix(h))
		}
	}
	if len(others) > 0 {
		network["no_masquerade"] = others
	}
	n, err := json.Marshal(network)
	require.NoError(f.t, err)
	return strings.NewReplacer("@REGISTRY_CA@", distro.InputsMount+"/registry/ca.pem", "@NETWORK@", string(n)).Replace(mvmdTemplate)
}

// registryUnit runs the test registry on a host, from the inputs disk, at fixture.RegistryAddr.
const registryUnit = `[Unit]
Description=the fleet tests' registry
[Service]
ExecStart=` + inputsBin + `/naru-registry -listen ` + fixture.RegistryAddr + ` -dir ` + distro.InputsMount + `/registry
[Install]
WantedBy=multi-user.target
`

// hostdArgs are mvm-hostd's flags on host i, with the files enroll writes: the clients' authorities,
// the region file, and enrollment with orch, which delivers the pair the host serves once it is
// admitted (ADR 0092). The machine gateway is mvmd's network.ipv4_gateway, where the host's egress
// gateway listens: without it hostd refuses a Machine's create (#941).
func (f *fleet) hostdArgs(i int) []string {
	args := []string{
		"--listen=0.0.0.0:" + hostPort, "--admitted-pair",
		"--client-ca=" + hostdEtc + "/client-ca.crt", "--host-file=" + hostdEtc + "/host.json",
		"--host-id=" + hostName(i), "--advertise=" + net.JoinHostPort(nodeIP(i), hostPort),
		"--management-prefix=" + managementPrefix, "--tunnel-port=51820", "--egress-interface=" + distro.FleetNIC,
		"--orch-url=https://" + net.JoinHostPort(nodeIP(1), orchPort), "--orch-ca-sha256=" + f.caSHA,
		"--enroll-key-file=" + hostdEtc + "/enroll.key", "--client-ca-store=/var/lib/naru/hostd/client-ca.pem",
		"--revocation-public-key=" + hostdEtc + "/revocation.pub",
		"--metrics-addr=" + net.JoinHostPort(distro.HarnessAddress, hostdMetricsPort),
		"--machine-gateway=" + gatewayOf(i),
	}
	if f.opts.lan {
		args = append(args, "--lan-interface="+distro.FleetNIC)
	}
	if f.runsProxy(i) {
		args = append(args, "--proxy-health-addr="+wire.ProxyHealthAddr, "--proxy-tls-port="+proxyTLSPort)
	}
	return args
}

func (f *fleet) runsProxy(i int) bool { return f.opts.proxy != nil && f.opts.proxy(i) }

// startProxy writes mvm-proxy's pair and flags on host i and starts it, as spec.proxy had init run it
// (lib/init/config's proxyService): its TLS listener on proxyTLSPort, its redirect listener on 80, and
// the routes file hostd writes in the proxy's group.
func (f *fleet) startProxy(i int) {
	f.sh(i, "install -d -o root -g mvm-proxy -m 0750 "+proxyEtc+" "+wire.ProxyRoutesDir)
	f.put(i, proxyEtc+"/zone.crt", 0o644, "root", f.zoneCert)
	f.put(i, proxyEtc+"/zone.key", 0o600, "mvm-proxy:mvm-proxy", f.zoneKey)
	args := []string{
		"--listen=0.0.0.0:" + proxyTLSPort, "--cert=" + proxyEtc + "/zone.crt", "--key=" + proxyEtc + "/zone.key",
		"--routes-file=" + wire.ProxyRoutesFile, "--revision-file=" + wire.ProxyRevisionFile, "--health-addr=" + wire.ProxyHealthAddr,
		"--redirect-listen=" + wire.ProxyRedirectListen,
	}
	f.put(i, "/etc/mvmd/mvm-proxy.env", 0o644, "root", "MVM_PROXY_ARGS="+strings.Join(args, " ")+"\n")
	f.sh(i, "systemctl enable --now mvm-proxy.service")
}

// zonePair is a throwaway wildcard certificate and its key, PEM, for the proxies' zone.
func zonePair(t *testing.T) (cert, key string) {
	t.Helper()
	return selfSigned(t, "*."+proxyZone)
}

// selfSigned is a throwaway certificate for name and its key, PEM.
func selfSigned(t *testing.T, name string) (cert, key string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	require.NoError(t, err)
	kd, err := x509.MarshalPKCS8PrivateKey(k)
	require.NoError(t, err)
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
}

// enroll configures host i as an operator does with the install guide and starts mvmd and mvm-hostd,
// which starts the egress gateway it wants, mvm-egress.service, and enrolls with the enrollment key.
// It returns the pairing code hostd's journal shows. A member of a cluster serves the pair its own
// signer issued and takes the flags mvmctl gen cluster-host renders.
func (f *fleet) enroll(i int, key string) string {
	f.put(i, "/etc/mvmd/mvmd.json.tmpl", 0o644, "root", f.mvmdTemplate(i))
	f.sh(i, "install -d -m 0700 "+hostdEtc)
	f.put(i, hostdEtc+"/revocation.pub", 0o644, "root", f.revPub)
	f.put(i, hostdEtc+"/enroll.key", 0o600, "root", key+"\n")
	if f.opts.cluster {
		eventually(f.t, hostName(i)+"'s signer has issued its host the pair hostd serves", func() bool {
			return f.node(i).Run(context.Background(), "test -s /var/lib/naru/signer/node/tls.crt", nil).Err == nil
		})
		f.genUnit(i, "hostd", "--orch-ca-sha256", f.caSHA)
	} else {
		f.put(i, hostdEtc+"/client-ca.crt", 0o644, "root", f.orchTrust)
		f.put(i, hostdEtc+"/host.json", 0o644, "root", `{"region":"eu-1","labels":{}}`+"\n")
		f.put(i, "/etc/mvmd/mvm-hostd.env", 0o644, "root", "MVM_HOSTD_ARGS="+strings.Join(f.hostdArgs(i), " ")+"\n")
	}
	f.put(i, "/etc/systemd/system/naru-registry.service", 0o644, "root", registryUnit)
	f.sh(i, "systemctl daemon-reload && systemctl enable --now naru-registry.service mvmd.service mvm-hostd.service")
	require.Equal(f.t, "active", strings.TrimSpace(f.sh(i, "systemctl is-active mvm-egress.service")), "mvm-egress on %s", hostName(i))
	if f.runsProxy(i) {
		f.startProxy(i)
	}
	vm := f.node(i)
	var journal string
	eventually(f.t, vm.Name+" shows a pairing code", func() bool {
		journal = vm.Journal(context.Background(), "mvm-hostd.service")
		return pairingCode.MatchString(journal)
	})
	all := pairingCode.FindAllStringSubmatch(journal, -1)
	return all[len(all)-1][1]
}

// saysAdmitted is whether host i's hostd logged its admission.
func (f *fleet) saysAdmitted(i int) bool {
	return distro.HasLine(f.node(i).Journal(context.Background(), "mvm-hostd.service"), "admitted")
}

// runProbe starts the test program name of the inputs disk on host i as a unit of its own, named for
// it, with the arguments. It prints its reports on its journal, which probeLine reads.
func (f *fleet) runProbe(i int, name string, args ...string) {
	words := append([]string{"systemd-run", "--unit=" + name, "--setenv=PATH=/usr/sbin:/usr/bin:/sbin:/bin", inputsBin + "/" + name}, args...)
	for k, w := range words {
		words[k] = distro.Quote(w)
	}
	f.sh(i, strings.Join(words, " "))
}

// journal is what the unit printed on host i's journal in the boot now running.
func (f *fleet) journal(i int, unit string) string {
	return f.node(i).Journal(context.Background(), unit)
}

// probeLine is the latest line the probe printed on host i under key, without the key.
func (f *fleet) probeLine(i int, probe, key string) string {
	return latestLine(f.journal(i, probe), key)
}

// latestLine is the latest complete line of journal under key, without the key.
func latestLine(journal, key string) string {
	lines := regexp.MustCompile(`naru94-`+regexp.QuoteMeta(key)+`: ([^\r\n]*)\r?\n`).FindAllStringSubmatch(journal, -1)
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1][1]
}

// enrollmentKey has root make an enrollment key and returns its secret (naru ADR 0121).
func (f *fleet) enrollmentKey() string {
	out := f.must(f.orch("enroll-key", "create"), "enroll-key create")
	m := secretLine.FindStringSubmatch(out)
	require.NotNil(f.t, m, out)
	return m[1]
}

// hostID is the ID of the pending host that shows the code, from `mvmctl host pending`.
func (f *fleet) hostID(code string) string {
	var id string
	eventually(f.t, "orch lists the host with the code pending", func() bool {
		r := f.orch("host", "pending")
		for line := range strings.SplitSeq(r.Stdout, "\n") {
			if fs := strings.Fields(line); len(fs) > 1 && fs[1] == code {
				id = fs[0]
				return true
			}
		}
		return false
	})
	return id
}

// admit has root admit the host that shows the code, with its region and labels (key=value).
func (f *fleet) admit(code, region string, labels ...string) string {
	id := f.hostID(code)
	args := []string{"host", "admit", id, "--code", code, "--region", region}
	for _, l := range labels {
		args = append(args, "--label", l)
	}
	f.must(f.orch(args...), "admit "+id)
	return id
}

// enrollAndAdmit takes every host through the enrollment and the admission, in the region with the
// labels, and returns the host IDs by host number once each host says it was admitted.
func (f *fleet) enrollAndAdmit(region string, labels ...string) map[int]string {
	ids := map[int]string{}
	for _, i := range f.hosts() {
		ids[i] = f.admit(f.enroll(i, f.enrollmentKey()), region, labels...)
	}
	for _, i := range f.hosts() {
		eventually(f.t, hostName(i)+" says it was admitted", func() bool { return f.saysAdmitted(i) })
	}
	return ids
}

func (f *fleet) orchURL(i int) string { return "https://" + f.forward(i, orchPort) }

// orchAs runs mvmctl as the person against the orch of control host i.
func (f *fleet) orchAs(p person, i int, args ...string) result {
	return nrun(append(append([]string{}, args...), "--orch-url", f.orchURL(i), "--orch-ca", f.orchCAFile, "--identity", p.file, "--passphrase-file", f.pass)...)
}

func (f *fleet) orch(args ...string) result { return f.orchAs(f.root, 1, args...) }
