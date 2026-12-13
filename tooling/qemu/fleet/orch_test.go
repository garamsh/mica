//go:build qemu_real

package fleet_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/identity"
)

// get is a request to the orch of control host i as root, over mutual TLS: the status and the body.
// Root's key is in its person file only (mvmctl operator person removes the plain key), so the
// request opens the file with the fleet's passphrase.
func (f *fleet) get(i int, method, path string) (int, []byte) {
	f.t.Helper()
	enc, err := os.ReadFile(f.root.file)
	require.NoError(f.t, err)
	pass, err := os.ReadFile(f.pass)
	require.NoError(f.t, err)
	p, err := identity.DecryptPerson(strings.TrimSpace(string(pass)), enc)
	require.NoError(f.t, err)
	pair := tls.Certificate{Certificate: [][]byte{p.Cert.Raw}, PrivateKey: p.Key}
	pool := x509.NewCertPool()
	require.True(f.t, pool.AppendCertsFromPEM([]byte(f.orchCA)))
	cl := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		Certificates: []tls.Certificate{pair}, RootCAs: pool, MinVersion: tls.VersionTLS13,
	}}}
	req, err := http.NewRequest(method, f.orchURL(i)+path, nil)
	require.NoError(f.t, err)
	resp, err := cl.Do(req)
	if err != nil {
		return 0, nil
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

type hostJSON struct {
	ID       string            `json:"id"`
	Region   string            `json:"region"`
	Labels   map[string]string `json:"labels"`
	LastSeen time.Time         `json:"lastSeen"`
	// MeshAddress is the address of the profile's mesh pool orch gave the host.
	MeshAddress string `json:"meshAddress"`
}

func (f *fleet) hostList(i int) []hostJSON {
	code, b := f.get(i, http.MethodGet, "/v1/hosts")
	if code != http.StatusOK {
		return nil
	}
	var hs []hostJSON
	_ = json.Unmarshal(b, &hs)
	return hs
}

type groupJSON struct {
	Spec struct {
		Count int `json:"count"`
	} `json:"spec"`
	Hash     string `json:"hash"`
	Observed bool   `json:"observed"`
	Members  []struct {
		ID           string `json:"id"`
		Host         string `json:"host"`
		TemplateHash string `json:"templateHash"`
		Phase        string `json:"phase"`
	} `json:"members"`
}

func (f *fleet) group(i int, name string) (groupJSON, bool) {
	code, b := f.get(i, http.MethodGet, "/v1/groups/"+name)
	var g groupJSON
	return g, code == http.StatusOK && json.Unmarshal(b, &g) == nil
}

// running is the members of the group that run, by host ID.
func (g groupJSON) running() map[string]int {
	out := map[string]int{}
	for _, m := range g.Members {
		if m.Phase == "running" {
			out[m.Host]++
		}
	}
	return out
}

func (g groupJSON) count(phase string) int {
	n := 0
	for _, m := range g.Members {
		if m.Phase == phase {
			n++
		}
	}
	return n
}

// groupFile is the group's spec as the operator's file, with the knobs the scenarios change. Its
// image is the one every host's registry serves.
func (f *fleet) groupFile(name string, count, memoryMiB int, extra string) string {
	// A stateful group may not surge: two instances would run at once.
	surge := 1
	if strings.Contains(extra, "stateful: true") {
		surge = 0
	}
	return f.file(fmt.Sprintf("%s-%d-%d.yaml", name, count, memoryMiB), fmt.Sprintf(`name: %s
count: %d
region: eu-1
template:
  form: image
  cpus: 1
  memoryMiB: %d
  version: %s@%s
  rootDiskBytes: 1073741824
rollout: {maxUnavailable: 1, maxSurge: %d}
minAvailable: %d
%s`, name, count, memoryMiB, image.Repository, image.Digest, surge, max(count-1, 0), extra))
}

var leadingLine = regexp.MustCompile(`"time":"([^"]+)"[^\n]*"msg":"leading","member":"([^"]+)"`)

// orchdLog is what mvm-orchd printed on control host i's journal in the boot now running.
func (f *fleet) orchdLog(i int) string { return f.journal(i, "mvm-orchd.service") }

// leader is the control host among alive whose orchd logged the latest "leading" line of its own
// member: orchd logs it when its member starts to lead. It is 0 when none does.
func (f *fleet) leader(alive []int) int {
	journals := make(map[int]string, len(alive))
	for _, i := range alive {
		journals[i] = f.orchdLog(i)
	}
	return latestLeader(journals)
}

// latestLeader is the control host of journals whose own member's "leading" line is the latest by the
// time on the line. Its place in the journal says nothing: journals of different hosts share no
// offsets.
func latestLeader(journals map[int]string) int {
	best, bestAt := 0, time.Time{}
	for i, j := range journals {
		for _, m := range leadingLine.FindAllStringSubmatch(j, -1) {
			at, err := time.Parse(time.RFC3339Nano, m[1])
			if err == nil && m[2] == orchName(i) && at.After(bestAt) {
				best, bestAt = i, at
			}
		}
	}
	return best
}

func TestLatestLeader_GoesByTheTimeOnTheLineNotItsPlaceInTheJournal(t *testing.T) {
	leading := func(at, member string) string {
		return `{"time":"2026-11-29T` + at + `Z","level":"INFO","msg":"leading","member":"` + member + `"}` + "\n"
	}
	// orch-2 led while orch-1 was out; orch-1 leads since it rejoined. Host 2's journal is the longer
	// one, and its line comes after more of it than orch-1's does.
	journals := map[int]string{
		1: "boot\n" + leading("05:24:37.858520307", "orch-1"),
		2: strings.Repeat("a warning\n", 50) + leading("05:22:39.950237753", "orch-2") + strings.Repeat("a warning\n", 50),
	}

	require.Equal(t, 1, latestLeader(journals))
	require.Equal(t, 0, latestLeader(map[int]string{3: leading("05:24:37.858520307", "orch-1")}), "a journal's line for another member is no lead of its own")
}

func TestFleet_OrchLeaderLossElectsAnotherAndEnrollmentKeepsTheRegionLabelsAndTheCodeIsTheJournals(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 3, hosts: 1})
	f.startOrch()
	h := f.hosts()[0]

	// Enrollment: the pairing code orch lists as pending is the code the host's own journal shows, and
	// the admission records the region and the labels.
	code := f.enroll(h, f.enrollmentKey())
	id := f.hostID(code)
	require.NotEmpty(t, id)
	assert.Contains(t, f.must(f.orch("host", "pending"), "host pending"), code, "orch lists the code the journal shows")
	f.admit(code, "eu-1", "disk=ssd", "rack=r7")
	eventually(t, "the host says it was admitted", func() bool { return f.saysAdmitted(h) })
	eventually(t, "orch lists the host with its region and labels", func() bool {
		for _, hs := range f.hostList(1) {
			if hs.ID == id {
				return hs.Region == "eu-1" && hs.Labels["disk"] == "ssd" && hs.Labels["rack"] == "r7"
			}
		}
		return false
	})

	// Killing the leader elects another, which keeps the host and the enrollment.
	var leader int
	eventually(t, "a member leads", func() bool { leader = f.leader(f.controls()); return leader != 0 })
	f.node(leader).Stop()
	var alive []int
	for _, i := range f.controls() {
		if i != leader {
			alive = append(alive, i)
		}
	}
	var next int
	eventually(t, "another member leads", func() bool { next = f.leader(alive); return next != 0 && next != leader })
	eventually(t, "the new leader keeps the host's region and labels", func() bool {
		for _, hs := range f.hostList(next) {
			if hs.ID == id {
				return hs.Region == "eu-1" && hs.Labels["disk"] == "ssd"
			}
		}
		return false
	})
	f.must(f.orchAs(f.root, next, "enroll-key", "create"), "the surviving cluster still takes a write")
}

func TestFleet_RolesAndOneRevocationListAcrossTheReplicas(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 3})
	f.startOrch()
	op, rd := f.operator("op", "operator"), f.operator("rd", "reader")

	// Before: an operator writes and a reader reads, on every member's orch.
	for _, i := range f.controls() {
		eventually(t, fmt.Sprintf("the operator is admitted by member %d", i), func() bool { return f.orchAs(op, i, "enroll-key", "create").Err == nil })
		eventually(t, fmt.Sprintf("the reader reads on member %d", i), func() bool { return f.orchAs(rd, i, "host", "pending").Err == nil })
		assert.Error(t, f.orchAs(rd, i, "enroll-key", "create").Err, "a reader does not write on member %d", i)
	}

	// Root revokes both at the first signer; the list reaches the other signers through orch's sync.
	for _, p := range []person{op, rd} {
		f.must(nrun(append([]string{"operator", "revoke", "--admin", f.root.file, "--passphrase-file", f.pass, "--serial", p.serial}, f.viaSigner()...)...), "revoke "+p.serial)
	}
	for _, i := range f.controls() {
		eventually(t, fmt.Sprintf("member %d refuses the revoked operator", i), func() bool { return f.orchAs(op, i, "enroll-key", "create").Err != nil })
		eventually(t, fmt.Sprintf("member %d refuses the revoked reader", i), func() bool { return f.orchAs(rd, i, "host", "pending").Err != nil })
		f.must(f.orchAs(f.root, i, "host", "pending"), fmt.Sprintf("root still reads on member %d", i))
	}
}

// keyProbe is the test program that scans a host's file systems for the private key of a public key
// it is given, outside the signer's directory, and prints what it found once.
const keyProbe = "naru-keyprobe"

var keyProbeLine = regexp.MustCompile(`naru96-keyprobe: scanned=(\d+) found=(\S+)`)

// probed is what the latest naru-keyprobe line of the journal says: the files scanned and the paths found.
func probed(journal string) (scanned int, found string) {
	all := keyProbeLine.FindAllStringSubmatch(journal, -1)
	if len(all) == 0 {
		return 0, ""
	}
	last := all[len(all)-1]
	scanned, _ = strconv.Atoi(last[1])
	return scanned, last[2]
}

func TestFleet_NoUnencryptedAuthorityKeyLiesOutsideTheSignersDirectory(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 3})
	f.startOrch()

	// The probe looks for the private keys of root and of the revocation list (the recovery key's
	// public half is a JSON document, and its private half is never on a host here), and for a
	// throwaway key the test plants on the last control host, which is the positive control.
	planted, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(planted)
	require.NoError(t, err)
	plantedKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pub, err := x509.MarshalPKIXPublicKey(&planted.PublicKey)
	require.NoError(t, err)
	public := f.rootCert + f.revPub + string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pub}))
	last := f.controls()[len(f.controls())-1]
	const plantedPath, publicPath = "/run/mvm-fleet/planted.key", "/run/mvm-fleet/public.pem"

	for _, i := range f.controls() {
		f.sh(i, "install -d -m 0700 /run/mvm-fleet")
		f.put(i, publicPath, 0o644, "root", public)
		if i == last {
			f.put(i, plantedPath, 0o600, "root", plantedKey)
		}
		f.runProbe(i, keyProbe, "--public-pem", publicPath)
	}
	for _, i := range f.controls() {
		eventually(t, hostName(i)+" has scanned its file systems", func() bool { n, _ := probed(f.journal(i, keyProbe)); return n > 0 })
		_, found := probed(f.journal(i, keyProbe))
		if i == last {
			assert.Equal(t, plantedPath, found, "the probe finds the planted key and nothing else on %s", hostName(i))
		} else {
			assert.Equal(t, "none", found, "no authority key is outside the signer's directory on %s", hostName(i))
		}
	}
}

// snapshot is the newest sealed etcd snapshot orch keeps, as the leader's member serves it.
func (f *fleet) snapshot(i int) string {
	var body []byte
	eventually(f.t, "orch serves its sealed snapshot", func() bool {
		code, b := f.get(i, http.MethodGet, "/v1/snapshots/latest")
		body = b
		return code == http.StatusOK && len(b) > 0
	})
	return f.file("orch.snapshot", string(body))
}

// lose is control host i after it lost what the signer and orch keep: both stopped, their
// directories and their files under /etc/mvmd removed.
func (f *fleet) lose(i int) {
	f.sh(i, "systemctl disable --now mvm-orchd.service mvm-signer.service && rm -rf /var/lib/mvm-orchd "+signerDir+" "+signerOut+
		" "+orchEtc+" "+signerEtc+" /etc/mvmd/mvm-orchd.env /etc/mvmd/mvm-signer.env")
}

func TestFleet_RestoresTheControlHostsFromTheSignersBundleAndOrchsSealedSnapshot(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 3, hosts: 1, vmMiB: 512})
	f.startOrch()
	hostIDs := f.enrollAndAdmit("eu-1", "disk=ssd")
	f.must(f.orch("group", "apply", "-f", f.groupFile("keep", 1, 256, "")), "group apply")
	eventually(t, "the group's member runs", func() bool { g, ok := f.group(1, "keep"); return ok && g.count("running") == 1 })

	// Taken before the loss: the signer's bundle, and the sealed snapshot of orch.
	bundle := filepath.Join(f.dir, "signer.bundle")
	f.must(nrun(append([]string{"signer", "bundle", "--admin", f.root.file, "--passphrase-file", f.pass, "--out", bundle}, f.viaSigner()...)...), "signer bundle")
	f.must(f.orch("orch", "backup"), "orch backup")
	snap := f.snapshot(1) // GET /v1/snapshots/latest, root only, the sealed bytes

	// Every control host loses the signer's and orch's state. The first one's signer is restored from
	// the bundle (naru ADR 0127): root's request signed offline for it and this host, and the recovery
	// key and its passphrase as files of the signer's user, which it reads on its host.
	authz := filepath.Join(f.dir, "restore.authorisation")
	f.must(nrun("signer", "restore", "--admin", f.root.file, "--passphrase-file", f.pass, "--bundle", bundle,
		"--host-id", hostName(1), "--ttl", "1h", "--out", authz), "sign the restore")
	sealed, err := os.ReadFile(bundle)
	require.NoError(t, err)
	request, err := os.ReadFile(authz)
	require.NoError(t, err)
	recKey, err := os.ReadFile(f.rec.key)
	require.NoError(t, err)
	pass, err := os.ReadFile(f.pass)
	require.NoError(t, err)
	for _, i := range f.controls() {
		f.lose(i)
	}
	restoreFiles := map[string]string{
		"bundle": base64.StdEncoding.EncodeToString(sealed) + "\n", "authorisation": string(request),
		"recovery.key": string(recKey), "recovery.pass": string(pass),
	}
	for name, content := range restoreFiles {
		f.put(1, signerEtc+"/"+name, 0o600, "mvm-signer:mvm-signer", content)
	}
	f.signerDirs(1)
	out := f.sh(1, "runuser -u mvm-signer -- mvm-signer restore --dir "+signerDir+" --host-id "+hostName(1)+
		" --bundle "+signerEtc+"/bundle --authorisation "+signerEtc+"/authorisation --recovery-key "+signerEtc+"/recovery.key --passphrase-file "+signerEtc+"/recovery.pass 2>&1")
	t.Log("mvm-signer restore: " + out)
	// The signer is restored: the recovery files leave the host, as the runbook's step 4 has it.
	f.sh(1, "rm -f "+signerEtc+"/recovery.key "+signerEtc+"/recovery.pass")
	f.startSigner(1)
	// The restored signer has the authorities it had, so root reaches it as before.
	eventually(t, "root reaches the restored signer on its socket", func() bool {
		r := nrun(append([]string{"orch", "ca"}, f.viaSigner()...)...)
		return r.Err == nil && strings.Contains(r.Stdout, f.caSHA)
	})

	// The first host's orch starts empty with --restore, alone in its cluster, and takes the snapshot
	// pushed by the operator, who decrypts it locally.
	f.runOrch(1, append(f.orchArgs(1, []int{1}, "new"), "--restore"))
	eventually(t, "the empty orch takes the snapshot", func() bool {
		return nrun("orch", "restore", "--snapshot", snap, "--recovery-key", f.rec.key, "--passphrase-file", f.pass,
			"--push", f.orchURL(1), "--orch-ca", f.orchCAFile, "--admin", f.root.file).Err == nil
	})

	// The other two join as new members, their signers as replicas of the restored one: each member
	// adds itself to the cluster with --join and takes the initial cluster from it.
	for _, i := range f.controls()[1:] {
		f.joinSigner(i)
		f.runOrch(i, f.orchArgs(i, f.controls(), "existing"))
	}
	for _, i := range f.controls() {
		eventually(t, fmt.Sprintf("restored member %d serves the group and the host", i), func() bool {
			g, ok := f.group(i, "keep")
			return ok && g.Spec.Count == 1 && len(f.hostList(i)) == 1
		})
	}
	// The host reconnects with the certificate it had: orch records a heartbeat after the restore.
	var before time.Time
	for _, hs := range f.hostList(1) {
		before = hs.LastSeen
	}
	id := hostIDs[f.hosts()[0]]
	eventually(t, "the admitted host heartbeats to the restored orch", func() bool {
		for _, hs := range f.hostList(1) {
			if hs.ID == id {
				return hs.LastSeen.After(before)
			}
		}
		return false
	})
	assert.Contains(t, strings.TrimSpace(f.must(f.orch("group", "get", "keep"), "group get")), "keep")
}

func TestFleet_GroupsKeepTheCountRollDrainReplaceOnALabelChangeAndFenceAStatefulMember(t *testing.T) {
	f := newFleet(t, fleetOpts{controls: 1, hosts: 2, vmMiB: 1536, vmCPUs: 4})
	f.startOrch()
	ids := map[int]string{}
	for _, i := range f.hosts() {
		ids[i] = f.admit(f.enroll(i, f.enrollmentKey()), "eu-1", "tier=a")
	}
	h1, h2 := f.hosts()[0], f.hosts()[1]

	// The count is kept: three members run.
	f.must(f.orch("group", "apply", "-f", f.groupFile("web", 3, 256, "")), "apply web")
	eventually(t, "three members run", func() bool { g, ok := f.group(1, "web"); return ok && g.count("running") == 3 })

	// A template change replaces the members one at a time and never takes more than maxUnavailable.
	f.must(f.orch("group", "apply", "-f", f.groupFile("web", 3, 320, "")), "apply web again")
	var lowest = 3
	eventually(t, "every member runs the new template", func() bool {
		g, ok := f.group(1, "web")
		if !ok {
			return false
		}
		lowest = min(lowest, g.count("running"))
		n := 0
		for _, m := range g.Members {
			if m.Phase == "running" && m.TemplateHash == g.Hash {
				n++
			}
		}
		return n == 3
	})
	assert.GreaterOrEqual(t, lowest, 2, "a rolling replace keeps at least count minus maxUnavailable running")

	// A smaller count removes the surplus member and leaves the others running.
	f.must(f.orch("group", "apply", "-f", f.groupFile("web", 2, 320, "")), "apply web smaller")
	eventually(t, "the surplus member is gone and two run", func() bool {
		g, ok := f.group(1, "web")
		return ok && g.count("running") == 2 && g.count("draining") == 0
	})
	f.must(f.orch("group", "apply", "-f", f.groupFile("web", 0, 320, "")), "apply web to none")
	eventually(t, "no member runs", func() bool { g, ok := f.group(1, "web"); return ok && g.count("running") == 0 })

	// A label change re-places the member: it requires tier=a and sits on the host that carries it, and
	// when the labels swap it moves to the other host.
	f.must(f.orch("host", "label", ids[h2], "--region", "eu-1", "--label", "tier=b"), "label the second host b")
	f.must(f.orch("group", "apply", "-f", f.groupFile("placed", 1, 256, "requiredLabels: {tier: a}\n")), "apply placed")
	eventually(t, "the member runs on the host labelled a", func() bool { g, ok := f.group(1, "placed"); return ok && g.running()[ids[h1]] == 1 })
	f.must(f.orch("host", "label", ids[h1], "--region", "eu-1", "--label", "tier=b"), "label the first host b")
	f.must(f.orch("host", "label", ids[h2], "--region", "eu-1", "--label", "tier=a"), "label the second host a")
	eventually(t, "the member is re-placed on the host that now carries a", func() bool {
		g, ok := f.group(1, "placed")
		return ok && g.running()[ids[h2]] == 1 && g.running()[ids[h1]] == 0
	})
	f.must(f.orch("group", "apply", "-f", f.groupFile("placed", 0, 256, "requiredLabels: {tier: a}\n")), "apply placed to none")

	// A stateful member is fenced: it runs on the host labelled a; when that host stops answering the
	// member waits for the fence to lapse, and only then is made on the other host.
	f.must(f.orch("group", "apply", "-f", f.groupFile("db", 1, 256, "requiredLabels: {tier: a}\nstateful: true\nfenceTTLSeconds: 30\n")), "apply db")
	eventually(t, "the stateful member runs on the host labelled a", func() bool { g, ok := f.group(1, "db"); return ok && g.running()[ids[h2]] == 1 })
	f.node(h2).Stop()
	eventually(t, "the member waits for its fence", func() bool { g, ok := f.group(1, "db"); return ok && g.count("fenced-waiting") == 1 })
	f.must(f.orch("host", "label", ids[h1], "--region", "eu-1", "--label", "tier=a"), "label the first host a")
	eventually(t, "the member runs on the other host once the fence lapsed", func() bool {
		g, ok := f.group(1, "db")
		return ok && g.running()[ids[h1]] == 1
	})
}
