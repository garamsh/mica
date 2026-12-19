//go:build qemu_real

package tests_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/garamsh/mvmd/tooling/qemu/internal/judge"
	"github.com/garamsh/mvmd/tooling/qemu/internal/mvmctl"
	"github.com/garamsh/mvmd/tooling/qemu/internal/node"
)

// The tests of the Node API (naru ADR 0017, naru ADR 0018) boot one Node with the user-data mvmctl writes,
// whose signer issues the Node API its certificate and root its first (naru ADR 0125), and run the mvmctl
// built from the checkout on the host against node-1's API through the host forward, as people the
// signer issued. Each waits on a condition: the
// API answering, a service listed, a line on the console.

var uuid = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// nodeAPI boots one Node with the Node API and waits for the Node to serve it.
func nodeAPI(t *testing.T) *node.Cluster {
	t.Helper()
	c := start(t, node.ClusterSpec{N: 1, GenNode: true, NodeAPI: true})
	require.NotNil(t, c.API)
	eventually(t, "the Node API answers an admin", func() bool { return ctl(c.API.Admin, "version").Err == nil })
	return c
}

// ctl runs the mvmctl of the checkout as the client file names, as an operator does: its first
// argument is the command, and the rest follow --config.
func ctl(file reach, args ...string) result { return ctlWith(tool, file, args...) }

// ctlWith is ctl for the mvmctl bin: the one an operator who installed a release has.
func ctlWith(bin mvmctl.Tool, file reach, args ...string) (r result) {
	// `get config` and `extension add` are two words, and the flags follow both.
	n := 1
	if args[0] == "get" || args[0] == "extension" {
		n = 2
	}
	cmd := append(append(append([]string{}, args[:n]...), file.Args()...), args[n:]...)
	res := bin.Run(cmd...)
	return result{Stdout: res.Stdout, Stderr: res.Stderr, Err: res.Err}
}

type result struct {
	Stdout, Stderr string
	Err            error
}

func (r result) refusal() string { return strings.TrimSpace(r.Stderr + r.Stdout) }

// versionOf reads the three lines `mvmctl version` prints.
func versionOf(t *testing.T, file reach) (version, bootID string) {
	t.Helper()
	r := ctl(file, "version")
	require.NoError(t, r.Err, r.refusal())
	for line := range strings.SplitSeq(r.Stdout, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 2 && f[0] == "version":
			version = f[1]
		case len(f) == 3 && f[0] == "boot" && f[1] == "ID":
			bootID = f[2]
		}
	}
	require.NotEmpty(t, version, r.Stdout)
	return version, bootID
}

// pids reads the NAME STATE PID columns of `mvmctl services`, by service name.
func pids(t *testing.T, file reach) map[string]string {
	t.Helper()
	r := ctl(file, "services")
	require.NoError(t, r.Err, r.refusal())
	out := map[string]string{}
	for i, line := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 3 {
			continue
		}
		if f[1] == "running" {
			out[f[0]] = f[2]
		}
	}
	return out
}

// revisionOf is the revision `mvmctl get config` prints in the status of its document.
func revisionOf(t *testing.T, file reach) int {
	t.Helper()
	return documentOf(t, file).Status.Revision
}

// userDataOf is the user-data the harness wrote for nd, beside its console.
func userDataOf(nd *node.Node) string {
	return filepath.Join(filepath.Dir(nd.ConsolePath()), "naru.yaml")
}

// servicesOf is the names of the services the Node's user-data lists, every one of which init starts.
func servicesOf(t *testing.T, nd *node.Node) []string {
	t.Helper()
	b, err := os.ReadFile(userDataOf(nd))
	require.NoError(t, err)
	var doc struct {
		Spec struct {
			Services []struct{ Name string }
		}
	}
	require.NoError(t, yaml.Unmarshal(b, &doc))
	var out []string
	for _, s := range doc.Spec.Services {
		out = append(out, s.Name)
	}
	require.NotEmpty(t, out, "the user-data lists services")
	return out
}

// patchFile writes a merge patch the way an operator keeps one.
func patchFile(t *testing.T, patch string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "patch.yaml")
	require.NoError(t, os.WriteFile(p, []byte(patch), 0o600))
	return p
}

// idle is a patch that gives the Node a service that does nothing but run: the image's stand-in with
// no work to wait for. Its args differ per timeout.
func idle(timeout string) string {
	return "spec:\n  services:\n    - name: naru49-idle\n      binary: /bin/naru-standin\n      args: [\"-timeout\", \"" + timeout + "\"]\n"
}

func TestNode_NodeAPIAnswersVersionServicesAndLogsAndRefusesAForeignClientAndAReaderTheApply(t *testing.T) {
	c := nodeAPI(t)
	n := c.Nodes[0]
	want := os.Getenv("MVM_VERSION")
	require.NotEmpty(t, want, "make test-qemu sets MVM_VERSION, the version the image was built with")

	// The console says the API serves, and not that it is off (what make judge-serial -node-api checks).
	expectAll(t, n, judge.NodeAPI(true))

	version, bootID := versionOf(t, c.API.Admin)
	assert.Equal(t, want, version, "naru-init reports the version the image was built with")
	assert.Regexp(t, uuid, bootID)
	for _, role := range []reach{c.API.Admin, c.API.Reader} {
		v, id := versionOf(t, role)
		assert.Equal(t, want, v)
		assert.Equal(t, bootID, id, "one boot, one ID, whoever asks")
	}

	eventually(t, "every service of node-1 is listed running", func() bool {
		running := pids(t, c.API.Reader)
		for _, s := range servicesOf(t, n) {
			if running[s] == "" {
				return false
			}
		}
		return true
	})

	logs := ctl(c.API.Reader, "logs", "registry")
	require.NoError(t, logs.Err, logs.refusal())
	assert.Contains(t, logs.Stdout, "serving", "the registry has logged that it serves by the time it is running")
	assert.Equal(t, 0, revisionOf(t, c.API.Reader), "the user-data is revision 0")

	// A client whose certificate is from another authority is refused, where the same file with the
	// authority's own certificate is not.
	foreign := ctl(c.API.Foreign, "version")
	require.Error(t, foreign.Err)
	assert.Contains(t, foreign.refusal(), "certificate", "the handshake refuses the foreign pair")
	assert.NoError(t, ctl(c.API.Admin, "version").Err)

	// A reader reads and cannot apply: the refusal is the Node's 403 and the revision stays.
	patch := patchFile(t, idle("1m"))
	denied := ctl(c.API.Reader, "apply", "-f", patch)
	require.Error(t, denied.Err)
	assert.Contains(t, denied.refusal(), "403")
	assert.Equal(t, 0, revisionOf(t, c.API.Admin), "a refused apply changes nothing")
	assert.NotContains(t, pids(t, c.API.Admin), "naru49-idle")
}

func TestNode_ANoRebootApplyAddsAServiceAndChangesItsArgsAndRestartsOnlyThatServiceWithoutRebooting(t *testing.T) {
	c := nodeAPI(t)
	admin := c.API.Admin
	_, bootID := versionOf(t, admin)
	before := pids(t, admin)
	require.NotEmpty(t, before)

	added := ctl(admin, "apply", "-f", patchFile(t, idle("1m")), "--mode", "no-reboot")
	require.NoError(t, added.Err, added.refusal())
	assert.Contains(t, added.Stdout, "applied revision 1")
	eventually(t, "the added service runs", func() bool { return pids(t, admin)["naru49-idle"] != "" })
	afterAdd := pids(t, admin)
	for name, pid := range before {
		assert.Equal(t, pid, afterAdd[name], "%s keeps its PID when a service is added", name)
	}

	changed := ctl(admin, "apply", "-f", patchFile(t, idle("2m")), "--mode", "no-reboot")
	require.NoError(t, changed.Err, changed.refusal())
	assert.Contains(t, changed.Stdout, "applied revision 2")
	eventually(t, "the changed service runs under a new PID", func() bool {
		pid := pids(t, admin)["naru49-idle"]
		return pid != "" && pid != afterAdd["naru49-idle"]
	})
	afterChange := pids(t, admin)
	for name, pid := range before {
		assert.Equal(t, pid, afterChange[name], "%s keeps its PID when another service's args change", name)
	}
	_, after := versionOf(t, admin)
	assert.Equal(t, bootID, after, "no reboot")
	assert.Equal(t, 2, revisionOf(t, admin))
}

func TestNode_ARefusedApplyLeavesTheRevisionAsItWasWhetherStaleInvalidOrNeedingAReboot(t *testing.T) {
	c := nodeAPI(t)
	admin := c.API.Admin
	require.NoError(t, ctl(admin, "apply", "-f", patchFile(t, idle("1m"))).Err)
	require.Equal(t, 1, revisionOf(t, admin))

	// 409: the revision the request names is no longer the Node's. mvmctl always names the current
	// one, so the request is made as the client file says, with the stale revision.
	status, body := rawApply(t, admin, 0, idle("3m"), "no-reboot")
	assert.Equal(t, http.StatusConflict, status, body)
	assert.Contains(t, body, `"revision":1`, "the answer names the stored revision")
	assert.Equal(t, 1, revisionOf(t, admin))

	// 422: a service name init refuses.
	invalid := ctl(admin, "apply", "-f", patchFile(t, "spec:\n  services:\n    - name: Not_A_Name\n      binary: /bin/naru-standin\n"))
	require.Error(t, invalid.Err)
	assert.Contains(t, invalid.refusal(), "422")
	assert.Contains(t, invalid.refusal(), "name")
	assert.Equal(t, 1, revisionOf(t, admin))

	// 422: a field only a reboot can change, under no-reboot.
	reboot := ctl(admin, "apply", "-f", patchFile(t, "spec:\n  api:\n    listen: \"0.0.0.0:50001\"\n"), "--mode", "no-reboot")
	require.Error(t, reboot.Err)
	assert.Contains(t, reboot.refusal(), "422")
	assert.Contains(t, reboot.refusal(), "spec.api.listen")
	assert.Equal(t, 1, revisionOf(t, admin))
}

func TestNode_AStagedApplyTakesEffectAfterTheRebootAtTheStoredRevision(t *testing.T) {
	c := nodeAPI(t)
	admin := c.API.Admin
	_, bootID := versionOf(t, admin)

	staged := ctl(admin, "apply", "-f", patchFile(t, idle("1m")), "--mode", "staged")
	require.NoError(t, staged.Err, staged.refusal())
	assert.Contains(t, staged.Stdout, "applied revision 1, mode staged")
	assert.Equal(t, 1, revisionOf(t, admin), "the change is stored")
	assert.NotContains(t, pids(t, admin), "naru49-idle", "and not yet in effect")

	require.NoError(t, c.Nodes[0].Reboot())
	eventually(t, "the Node serves its API after the reboot", func() bool { return ctl(admin, "version").Err == nil })
	_, after := versionOf(t, admin)
	assert.NotEqual(t, bootID, after, "a reboot is a new boot")
	eventually(t, "the staged service runs after the reboot", func() bool { return pids(t, admin)["naru49-idle"] != "" })
	assert.Equal(t, 1, revisionOf(t, admin), "the Node booted at the stored revision")
}

func TestNode_UserDataOfV030FormWithNoSpecAPIBootsWithItsServicesAndLogsThatTheAPIIsOff(t *testing.T) {
	c := start(t, node.ClusterSpec{N: 1, GenNode: true})
	n := c.Nodes[0]

	userData, err := os.ReadFile(filepath.Join(filepath.Dir(n.ConsolePath()), "naru.yaml"))
	require.NoError(t, err)
	var parsed struct {
		Spec map[string]any `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(userData, &parsed))
	require.NotEmpty(t, parsed.Spec["services"], "the user-data has its services")
	assert.NotContains(t, parsed.Spec, "api", "the form v0.3.0 wrote: no spec.api")

	expectAll(t, n, judge.NodeAPI(false))
	for _, s := range servicesOf(t, n) {
		require.NoError(t, n.WaitFor(context.Background(), bootTimeout, "started", "service="+s), s)
	}
}

// rawApply posts a patch at an explicit revision to the Node API with the client file's pair, as
// mvmctl cannot: it always names the Node's current revision.
func rawApply(t *testing.T, file reach, revision int, patchYAML, mode string) (int, string) {
	t.Helper()
	hc, endpoint := apiClient(t, file)
	var patch map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(patchYAML), &patch))
	payload, err := json.Marshal(map[string]any{"revision": revision, "patch": patch, "mode": mode})
	require.NoError(t, err)
	resp, err := hc.Post("https://"+endpoint+"/v1/config", "application/json", bytes.NewReader(payload))
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	var out bytes.Buffer
	_, err = out.ReadFrom(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, out.String()
}

// reach is how mvmctl reaches a Node's API or a host's: a person node-1's signer issued
// (node.Person), or a client file (clientFile).
type reach interface{ Args() []string }

// clientFile is a Node API client file: one the mvmctl of a release from before naru ADR 0125 item 8
// wrote (gen api-client), or one the harness signed under a TEST-ONLY authority (testNodeAPI) for a
// Node that runs no signer.
type clientFile string

// Args are mvmctl's flags for the file.
func (f clientFile) Args() []string { return []string{"--config", string(f)} }

// apiClient is an HTTPS client with the pair of the person or of the client file, and the endpoint.
func apiClient(t *testing.T, who reach) (*http.Client, string) {
	t.Helper()
	var (
		pair     tls.Certificate
		caPEM    []byte
		endpoint string
		name     string
	)
	switch w := who.(type) {
	case node.Person:
		p, err := w.Open()
		require.NoError(t, err)
		pair = tls.Certificate{Certificate: [][]byte{p.Cert.Raw}, PrivateKey: p.Key, Leaf: p.Cert}
		caPEM, err = os.ReadFile(w.HostCA)
		require.NoError(t, err)
		endpoint, name = w.Endpoint, w.ServerName
	case clientFile:
		b, err := os.ReadFile(string(w))
		require.NoError(t, err)
		var f struct {
			Endpoints            []string `yaml:"endpoints"`
			CA, Certificate, Key string
		}
		require.NoError(t, yaml.Unmarshal(b, &f))
		pair, err = tls.X509KeyPair([]byte(f.Certificate), []byte(f.Key))
		require.NoError(t, err)
		caPEM, endpoint = []byte(f.CA), f.Endpoints[0]
	default:
		t.Fatalf("no client for %T", who)
	}
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(caPEM))
	hc := &http.Client{Timeout: time.Minute, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}, ServerName: name}}}
	return hc, endpoint
}

// extensionTable is the lines of `mvmctl extension list` after the header, by digest, or the error
// of the call. A wait for a Node that is still booting polls it: its API refuses connections until
// init listens.
func extensionTable(file reach) (map[string][]string, error) { return extensionTableWith(tool, file) }

// extensionTableWith is extensionTable for the mvmctl bin: the one an operator who installed a
// release has.
func extensionTableWith(bin mvmctl.Tool, file reach) (map[string][]string, error) {
	r := ctlWith(bin, file, "extension", "list")
	if r.Err != nil {
		return nil, fmt.Errorf("%w: %s", r.Err, r.refusal())
	}
	rows := map[string][]string{}
	for i, line := range strings.Split(strings.TrimSpace(r.Stdout), "\n") {
		if f := strings.Fields(line); i > 0 && len(f) >= 5 {
			rows[f[2]] = f
		}
	}
	return rows, nil
}

// extensionRows is extensionTable for a Node that is up: a failed call fails the test.
func extensionRows(t *testing.T, file reach) map[string][]string {
	t.Helper()
	rows, err := extensionTable(file)
	require.NoError(t, err)
	return rows
}

// mountedAt is where a Node mounts the naru-orch extension spec.extensions names (naru ADR 0055).
const mountedAt = "/usr/lib/naru/extensions/naru-orch"

// secondImage writes a second image of the naru-orch extension and returns its path and SHA-256: the
// same file system with a block of zeros after it, which squashfs does not read, since its superblock
// gives the bytes the file system uses. The Node stores it under a digest of its own beside the image
// node-1's signer runs from, which spec.extensions names and the Node has mounted.
func secondImage(t *testing.T) (path, digest string) {
	t.Helper()
	b, err := os.ReadFile(inputs.Extension.Image)
	require.NoError(t, err)
	b = append(b, make([]byte, 4096)...)
	path = filepath.Join(t.TempDir(), "naru-orch-second.sqfs")
	require.NoError(t, os.WriteFile(path, b, 0o644))
	sum := sha256.Sum256(b)
	return path, hex.EncodeToString(sum[:])
}

func TestNode_ASystemExtensionIsDeliveredOverTheNodeAPIAndListedWithoutBeingMounted(t *testing.T) {
	c := nodeAPI(t)
	admin, ext := c.API.Admin, inputs.Extension

	// The data disk stores the extension node-1's signer runs from, and spec.extensions names it.
	rows := extensionRows(t, admin)
	require.Contains(t, rows, ext.SHA256)
	assert.Equal(t, mountedAt, rows[ext.SHA256][len(rows[ext.SHA256])-1], "spec.extensions names the signer's extension: it is mounted")

	// Delivered, then removed: the Node checks the digest of what it reads and the manifest in it, and
	// stores an image no spec.extensions names without mounting it.
	image, digest := secondImage(t)
	r := ctl(admin, "extension", "add", image)
	require.NoError(t, r.Err, r.refusal())
	assert.Contains(t, r.Stdout, "name: naru-orch, sha256: "+digest)
	rows = extensionRows(t, admin)
	require.Contains(t, rows, digest)
	assert.Equal(t, "no", rows[digest][len(rows[digest])-1], "no spec.extensions names it: it is stored, not mounted")
	r = ctl(admin, "extension", "remove", digest)
	require.NoError(t, r.Err, r.refusal())
	rows = extensionRows(t, admin)
	assert.NotContains(t, rows, digest)
	assert.Contains(t, rows, ext.SHA256, "the removal removed that image only")

	// A reader may list and may not deliver or remove.
	assert.NoError(t, ctl(c.API.Reader, "extension", "list").Err)
	assert.Error(t, ctl(c.API.Reader, "extension", "add", image).Err)
	assert.Error(t, ctl(c.API.Reader, "extension", "remove", ext.SHA256).Err)
}

func TestNode_ASpecExtensionIsMountedReadOnlyAtBootAndAMountedOneCannotBeRemoved(t *testing.T) {
	c := nodeAPI(t)
	admin, ext := c.API.Admin, inputs.Extension
	image, digest := secondImage(t)
	r := ctl(admin, "extension", "add", image)
	require.NoError(t, r.Err, r.refusal())

	// spec.extensions changes only at a boot (naru ADR 0055): staged, then the Node boots again, and the
	// signer runs from the second image, which holds the same programs. The list merges by sha256
	// (naru ADR 0018), so the patch removes the first image's entry and adds the second's.
	patch := "spec:\n  extensions:\n    - {sha256: " + ext.SHA256 + ", \"$patch\": delete}\n    - {name: naru-orch, sha256: " + digest + "}\n"
	r = ctl(admin, "apply", "-f", patchFile(t, patch), "--mode", "staged")
	require.NoError(t, r.Err, r.refusal())
	assert.Error(t, ctl(admin, "apply", "-f", patchFile(t, patch)).Err, "a live apply refuses a change of spec.extensions")
	require.NoError(t, c.Nodes[0].Reboot())
	eventually(t, "the Node API answers after the boot", func() bool { return ctl(admin, "version").Err == nil })

	rows := extensionRows(t, admin)
	row := rows[digest]
	require.NotNil(t, row, "the second image is still stored")
	assert.Equal(t, mountedAt, row[len(row)-1], "the Node mounted the image spec.extensions names now")
	require.NotNil(t, rows[ext.SHA256], "the first image is still stored")
	assert.Equal(t, "no", rows[ext.SHA256][len(rows[ext.SHA256])-1], "and not mounted: spec.extensions no longer names it")
	r = ctl(admin, "extension", "remove", digest)
	require.Error(t, r.Err)
	assert.Contains(t, r.refusal(), "409")
	assert.Contains(t, extensionRows(t, admin), digest, "the refusal removed nothing")
}
