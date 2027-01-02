package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/garamsh/mica/lib/nodeapi"
	"github.com/garamsh/mica/lib/plugin"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
	"github.com/garamsh/mica/lib/trust"
	"github.com/garamsh/mica/lib/workspaceapi"
)

// fakeRegistry serves the blobs it holds by digest, counting each read, and
// no signature.
type fakeRegistry struct {
	mu    sync.Mutex
	blobs map[string][]byte
	reads map[string]int
	// fail, while set, fails every read.
	fail error
	// corrupt, while set, serves other bytes for a blob.
	corrupt bool
	// gate, while set, holds each read until it is closed.
	gate chan struct{}
}

func (f *fakeRegistry) add(b []byte) string {
	sum := sha256.Sum256(b)
	d := "sha256:" + hex.EncodeToString(sum[:])
	f.blobs[d] = b
	return d
}

func (f *fakeRegistry) read(d string) ([]byte, error) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	f.reads[d]++
	b, ok := f.blobs[d]
	if !ok {
		return nil, errors.New("not found")
	}
	if f.corrupt {
		return bytes.Repeat([]byte{'x'}, len(b)), nil
	}
	return b, nil
}

func (f *fakeRegistry) Manifest(_ context.Context, _ string, d trust.Digest) ([]byte, error) {
	return f.read(d.String())
}

func (f *fakeRegistry) Blob(_ context.Context, _ string, b PluginBlob) (io.ReadCloser, error) {
	raw, err := f.read(b.Digest.String())
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(raw)), nil
}

func (f *fakeRegistry) Signatures(context.Context, string, trust.Digest) ([]trust.Signature, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return nil, f.fail
}

func (f *fakeRegistry) readsOf(d string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[d]
}

// fakePolicy answers one TrustPolicy.
type fakePolicy struct {
	spec  workspaceapi.TrustPolicySpec
	found bool
	err   error
}

func (f *fakePolicy) TrustPolicy(context.Context) (workspaceapi.TrustPolicySpec, bool, error) {
	return f.spec, f.found, f.err
}

// testPlugin is a plugin artifact the fake registry holds.
type testPlugin struct {
	manifest, config, usr string
}

// addPlugin puts a plugin named name of artifactType in reg.
func addPlugin(t *testing.T, reg *fakeRegistry, name, artifactType string) testPlugin {
	t.Helper()
	config, err := json.Marshal(plugin.Config{Name: name, Version: "1.0.0", Base: plugin.Base{OSID: "ubuntu", OSVersionID: "24.04", Architecture: "amd64"}})
	require.NoError(t, err)
	usrBytes := []byte("erofs of " + name)
	p := testPlugin{config: reg.add(config), usr: reg.add(usrBytes)}
	manifest, err := json.Marshal(map[string]any{
		"schemaVersion": 2,
		"mediaType":     "application/vnd.oci.image.manifest.v1+json",
		"artifactType":  artifactType,
		"config":        map[string]any{"mediaType": plugin.MediaTypeConfig, "digest": p.config, "size": len(config)},
		"layers":        []map[string]any{{"mediaType": plugin.MediaTypeUsrLayer, "digest": p.usr, "size": len(usrBytes)}},
	})
	require.NoError(t, err)
	p.manifest = reg.add(manifest)
	return p
}

var ws2 = nodeapi.Sandbox{Namespace: "team-a", Name: "ws-2"}

type pluginsFixture struct {
	rt        *fakeRuntime
	plugins   *Plugins
	reg       *fakeRegistry
	policy    *fakePolicy
	sandboxes *fakeSandboxes
	templates *fakeTemplates
	client    v1alpha1.ShimServiceClient
	dir       string
	now       time.Time
}

// newPlugins runs the Pods of ws-1 and ws-2 on the node, each Sandbox
// annotated as given.
func newPlugins(t *testing.T, ws1Annotations, ws2Annotations map[string]string) *pluginsFixture {
	t.Helper()
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	client := shimClient(t, path)
	startPod(t, client, "pod-1", "ctr-1")
	startPodNamed(t, shim, "pod-2", "ctr-2", "ws-2", "uid-2")
	f := &pluginsFixture{
		rt:     rt,
		client: client,
		reg:    &fakeRegistry{blobs: map[string][]byte{}, reads: map[string]int{}},
		policy: &fakePolicy{},
		sandboxes: &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
			ws1: {ResourceVersion: "1", Annotations: ws1Annotations, Conditions: []metav1.Condition{{Type: "Ready", Status: metav1.ConditionTrue, Reason: "DependenciesReady"}}},
			ws2: {ResourceVersion: "1", Annotations: ws2Annotations},
		}},
		templates: &fakeTemplates{},
		dir:       filepath.Join(t.TempDir(), "plugins"),
		now:       time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
	}
	var err error
	f.plugins, err = NewPlugins(shim, f.sandboxes, f.templates, PluginOptions{Registry: f.reg, Policies: f.policy, Dir: f.dir, Endpoint: "https://10.0.0.5:7443", Interval: time.Hour}, testLog())
	require.NoError(t, err)
	f.plugins.now = func() time.Time { return f.now }
	rt.set(func() { rt.layerDir = filepath.Join(f.dir, "sha256") })
	return f
}

// machine answers the Machine of the Sandbox's VM.
func (f *pluginsFixture) machine(t *testing.T, sandbox nodeapi.Sandbox) string {
	t.Helper()
	h, ok := f.plugins.shim.heldVMs()[sandbox]
	require.True(t, ok, "the node holds the VM of %s", sandbox.Name)
	return h.machineID
}

// settle makes a pass, waits for the pulls it started, and makes another.
func (f *pluginsFixture) settle(t *testing.T) {
	t.Helper()
	f.plugins.pass(t.Context())
	f.plugins.puller.wait()
	f.plugins.pass(t.Context())
}

func (f *pluginsFixture) statuses(t *testing.T, sandbox nodeapi.Sandbox) []pluginStatus {
	t.Helper()
	raw, ok := f.sandboxes.objects[sandbox].Annotations[AnnotationPluginsStatus]
	require.True(t, ok, "%s carries %s", sandbox.Name, AnnotationPluginsStatus)
	var out []pluginStatus
	require.NoError(t, json.Unmarshal([]byte(raw), &out))
	return out
}

func (f *pluginsFixture) condition(t *testing.T, sandbox nodeapi.Sandbox) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(f.sandboxes.objects[sandbox].Conditions, ConditionPlugins)
	require.NotNil(t, c, "%s carries %s", sandbox.Name, ConditionPlugins)
	return c
}

func listOf(entries ...string) map[string]string {
	return map[string]string{annotationPlugins: "[" + strings.Join(entries, ",") + "]"}
}

func entry(name, ref string, enabled bool) string {
	b, _ := json.Marshal(map[string]any{"name": name, "ref": ref, "enabled": enabled})
	return string(b)
}

// Two VMs wanting one plugin are reported Pulling, then, once the node holds
// it, Applied: each blob is read from the registry once and kept as one
// read-only file under sha256/, which both VMs attach (ADR 0122 item 2).
func TestPlugins_PullsAPluginTwoVMsWantOnceIntoOneFile(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPlugin(t, f.reg, "node", plugin.ArtifactType)
	ref := "registry.test/plugins/node:1.0.0@" + node.manifest
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", ref, true))
	f.sandboxes.objects[ws2].Annotations = listOf(entry("node", ref, true))

	f.reg.gate = make(chan struct{})
	f.plugins.pass(t.Context())
	for _, ws := range []nodeapi.Sandbox{ws1, ws2} {
		s := f.statuses(t, ws)
		require.Len(t, s, 1)
		assert.Equal(t, PluginPulling, s[0].State)
		assert.Equal(t, node.manifest, s[0].Digest)
		assert.Equal(t, metav1.ConditionUnknown, f.condition(t, ws).Status)
	}
	close(f.reg.gate)
	f.plugins.puller.wait()
	f.now = f.now.Add(time.Second)
	f.plugins.pass(t.Context())

	for _, ws := range []nodeapi.Sandbox{ws1, ws2} {
		s := f.statuses(t, ws)
		require.Len(t, s, 1)
		assert.Equal(t, PluginApplied, s[0].State)
		assert.Equal(t, ReasonPluginApplied, s[0].Reason)
		assert.Equal(t, "node 1.0.0 merged", s[0].Message)
		assert.True(t, s[0].Since.Time.Equal(f.now), "since moves with the state")
		c := f.condition(t, ws)
		assert.Equal(t, metav1.ConditionTrue, c.Status)
		assert.Equal(t, ReasonPluginsApplied, c.Reason)
	}
	l1, merged1 := f.rt.pluginState(f.machine(t, ws1))
	l2, merged2 := f.rt.pluginState(f.machine(t, ws2))
	assert.Equal(t, []string{"node"}, merged1)
	assert.Equal(t, []string{"node"}, merged2)
	require.Len(t, l1, 1)
	require.Len(t, l2, 1)
	assert.Equal(t, node.usr, l1[0].digest)
	a, err := os.Stat(l1[0].path)
	require.NoError(t, err)
	b, err := os.Stat(l2[0].path)
	require.NoError(t, err)
	assert.True(t, os.SameFile(a, b), "both VMs attached the one file of the cache: %s and %s", l1[0].path, l2[0].path)
	assert.NotNil(t, meta.FindStatusCondition(f.sandboxes.objects[ws1].Conditions, "Ready"), "another condition stays")
	for _, d := range []string{node.manifest, node.config, node.usr} {
		assert.Equal(t, 1, f.reg.readsOf(d), "%s is read from the registry once", d)
		fi, err := os.Stat(filepath.Join(f.dir, "sha256", strings.TrimPrefix(d, "sha256:")))
		require.NoError(t, err, "the node holds %s", d)
		assert.Equal(t, os.FileMode(0o444), fi.Mode().Perm(), "%s is read-only", d)
	}
	entries, err := os.ReadDir(filepath.Join(f.dir, "sha256"))
	require.NoError(t, err)
	assert.Len(t, entries, 3, "one file per blob, whatever the number of VMs")

	writes := f.sandboxes.writes
	f.now = f.now.Add(time.Second)
	f.plugins.pass(t.Context())
	assert.Equal(t, writes, f.sandboxes.writes, "an unchanged state is not written again")

	f.now = f.now.Add(pluginRecheck)
	f.settle(t)
	assert.Equal(t, 1, f.reg.readsOf(node.usr), "a recheck reads the signatures, not the blobs the node holds")
	assert.Equal(t, writes, f.sandboxes.writes, "nor does it move since")
}

// Turning a plugin off reports it Disabled with no pull, and an empty list
// is every plugin applied; taking the list off takes the status off.
func TestPlugins_TurnsAPluginOffAndTakesTheStatusOffWithTheList(t *testing.T) {
	node := testDigest
	f := newPlugins(t, map[string]string{"keep": "me"}, nil)
	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = "[" + entry("node", "registry.test/plugins/node@"+node, false) + "]"
	f.settle(t)
	s := f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, PluginDisabled, s[0].State)
	assert.Equal(t, 0, f.reg.readsOf(node), "a plugin turned off is not pulled")
	assert.Equal(t, metav1.ConditionTrue, f.condition(t, ws1).Status)

	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = "[]"
	f.settle(t)
	assert.Empty(t, f.statuses(t, ws1))
	assert.Equal(t, ReasonPluginsApplied, f.condition(t, ws1).Reason)

	delete(f.sandboxes.objects[ws1].Annotations, annotationPlugins)
	f.settle(t)
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationPluginsStatus)
	assert.Nil(t, meta.FindStatusCondition(f.sandboxes.objects[ws1].Conditions, ConditionPlugins))
	assert.Equal(t, "me", f.sandboxes.objects[ws1].Annotations["keep"], "another annotation stays")
	assert.NotContains(t, f.sandboxes.objects[ws2].Annotations, AnnotationPluginsStatus, "a Sandbox with no list gets no status")
}

// A plugin the TrustPolicy refuses is Failed with Untrusted and nothing of it
// is kept; the same plugin under a policy that requires no signature is
// pulled, which shows the refusal is the policy's.
func TestPlugins_RefusesAPluginTheTrustPolicyRefuses(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPlugin(t, f.reg, "node", plugin.ArtifactType)
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", "registry.test/plugins/node@"+node.manifest, true))
	f.policy.spec, f.policy.found = workspaceapi.TrustPolicySpec{RequireSignature: true}, true

	f.settle(t)
	s := f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, PluginFailed, s[0].State)
	assert.Equal(t, ReasonPluginUntrusted, s[0].Reason)
	assert.Contains(t, s[0].Message, "is Unsigned")
	assert.Equal(t, 0, f.reg.readsOf(node.usr), "a refused plugin's layers are not pulled")
	entries, err := os.ReadDir(filepath.Join(f.dir, "sha256"))
	require.NoError(t, err)
	assert.Empty(t, entries, "nothing of a refused plugin is kept")

	f.policy.spec.RequireSignature = false
	f.now = f.now.Add(pluginRetry)
	f.settle(t)
	assert.Equal(t, ReasonPluginApplied, f.statuses(t, ws1)[0].Reason, "the control: allowed, it is pulled and applied")
}

// Each failure is the plugin's own: the others of the list go on.
func TestPlugins_ReportsEachFailureOnItsOwnPlugin(t *testing.T) {
	f := newPlugins(t, nil, nil)
	good := addPlugin(t, f.reg, "good", plugin.ArtifactType)
	other := addPlugin(t, f.reg, "other", "application/vnd.example.other")
	f.sandboxes.objects[ws1].Annotations = listOf(
		entry("tagged", "registry.test/plugins/go:1.26", true),
		entry("other", "registry.test/plugins/other@"+other.manifest, true),
		entry("missing", "registry.test/plugins/missing@"+testDigest, true),
		entry("good", "registry.test/plugins/good@"+good.manifest, true),
	)
	f.settle(t)
	s := f.statuses(t, ws1)
	require.Len(t, s, 4)
	for i, want := range []string{ReasonPluginNotPinned, ReasonPluginNotAPlugin, ReasonPluginPullFailed} {
		assert.Equal(t, PluginFailed, s[i].State, s[i].Name)
		assert.Equal(t, want, s[i].Reason, s[i].Name)
	}
	assert.Equal(t, PluginApplied, s[3].State, "the control: the good plugin is applied")
	c := f.condition(t, ws1)
	assert.Equal(t, ReasonPluginNotPinned, c.Reason, "the condition names the first plugin not applied")
	assert.True(t, strings.HasPrefix(c.Message, "tagged: "))
}

// A blob whose bytes are not its digest is refused and not kept, and a
// failed pull is tried again after pluginRetry, not before.
func TestPlugins_RefusesABlobNotItsDigestAndRetriesAFailedPull(t *testing.T) {
	f := newPlugins(t, nil, nil)
	node := addPlugin(t, f.reg, "node", plugin.ArtifactType)
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", "registry.test/plugins/node@"+node.manifest, true))
	f.reg.corrupt = true
	f.settle(t)
	s := f.statuses(t, ws1)
	assert.Equal(t, ReasonPluginPullFailed, s[0].Reason)
	assert.Contains(t, s[0].Message, "the manifest read is not "+node.manifest)
	entries, err := os.ReadDir(filepath.Join(f.dir, "sha256"))
	require.NoError(t, err)
	assert.Empty(t, entries)

	f.reg.corrupt = false
	f.now = f.now.Add(pluginRetry - time.Second)
	f.settle(t)
	assert.Equal(t, ReasonPluginPullFailed, f.statuses(t, ws1)[0].Reason, "not retried before pluginRetry")
	f.now = f.now.Add(time.Second)
	f.settle(t)
	assert.Equal(t, ReasonPluginApplied, f.statuses(t, ws1)[0].Reason)
}

// A Sandbox without a list takes its SandboxTemplate's; its own replaces
// it; a list that is not ADR 0122 item 9's form sets the condition false.
func TestPlugins_TakesTheTemplatesListUnlessTheSandboxHasOne(t *testing.T) {
	f := newPlugins(t, map[string]string{annotationTemplateRef: "base"}, nil)
	f.templates.annotations = listOf(entry("node", "registry.test/plugins/node@"+testDigest, false))
	f.settle(t)
	s := f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, "node", s[0].Name)

	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = "[" + entry("go", "registry.test/plugins/go@"+testDigest, false) + "]"
	f.settle(t)
	s = f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, "go", s[0].Name)

	f.sandboxes.objects[ws1].Annotations[annotationPlugins] = `{"go":true}`
	f.settle(t)
	c := f.condition(t, ws1)
	assert.Equal(t, metav1.ConditionFalse, c.Status)
	assert.Equal(t, ReasonPluginsInvalid, c.Reason)
	assert.Contains(t, c.Message, "the Sandbox's "+annotationPlugins)
	assert.Equal(t, "go", f.statuses(t, ws1)[0].Name, "the statuses stay as they were")
}

// The status leaves the Sandbox with its Pod, unless another node's endpoint
// is on it, the status then being that node's.
func TestPlugins_WithdrawsTheStatusWhenThePodLeavesTheNode(t *testing.T) {
	list := "[" + entry("node", "registry.test/plugins/node@"+testDigest, false) + "]"
	f := newPlugins(t, map[string]string{annotationPlugins: list}, map[string]string{annotationPlugins: list})
	f.settle(t)
	f.statuses(t, ws1)
	f.statuses(t, ws2)
	f.sandboxes.objects[ws2].Annotations[AnnotationNodeEndpoint] = "https://10.0.0.6:7443"

	deletePod(t, f.client, "pod-1", "ctr-1")
	deletePod(t, f.client, "pod-2", "ctr-2")
	f.plugins.pass(t.Context())
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationPluginsStatus)
	assert.Nil(t, meta.FindStatusCondition(f.sandboxes.objects[ws1].Conditions, ConditionPlugins))
	assert.Contains(t, f.sandboxes.objects[ws2].Annotations, AnnotationPluginsStatus, "another node's status stays")
	assert.Empty(t, f.plugins.reported)
}

// The blobs of the layers a VM not running had attached stay in the cache
// after a restart of the node agent, though its list was taken off: its
// records keep the layers it was last seen with, and its restore or start
// attaches them. The control is the same VM with no layers recorded, whose
// blobs leave the cache.
func TestPlugins_KeepsTheBlobsOfAVMNotRunningAfterARestart(t *testing.T) {
	for name, recorded := range map[string]bool{"layers recorded": true, "no layers recorded": false} {
		t.Run(name, func(t *testing.T) {
			f := newPlugins(t, nil, nil)
			node := addPluginOf(t, f.reg, "node", "ubuntu", plugin.Requirements{}, "/usr/bin/node-server")
			f.sandboxes.objects[ws1].Annotations = listOf(entry("node", "registry.test/plugins/node@"+node.manifest, true))
			f.settle(t)
			require.Equal(t, PluginApplied, f.state(t, "node").State)
			require.Contains(t, record(t, f.plugins.shim, "pod-1").PluginLayers, node.usr, "the setup: the records keep the VM's layers")

			f.rt.setState(f.machine(t, ws1), v1alpha2.MachineState_MACHINE_STATE_PAUSED)
			if !recorded {
				f.plugins.shim.update("pod-1", func(c *container) { c.PluginLayers = nil })
			}
			f.sandboxes.objects[ws1].Annotations = map[string]string{}
			restarted, err := NewPlugins(f.plugins.shim, f.sandboxes, f.templates, PluginOptions{Registry: f.reg, Policies: f.policy, Dir: f.dir, Interval: time.Hour}, testLog())
			require.NoError(t, err)
			restarted.pass(t.Context())
			restarted.pass(t.Context())
			assert.Equal(t, recorded, f.cached(t, node.usr))
		})
	}
}

// A TrustPolicy whose signers cannot be read verifies no plugin: one that
// requires a signature refuses it as unreadable, and one that requires none
// takes it, its status saying the signature was not checked and why, as the
// image webhooks allow a Pod with a warning.
func TestPlugins_ATrustPolicyWhoseSignersCannotBeReadRefusesOnlyWhatItRequires(t *testing.T) {
	broken := func(required bool) workspaceapi.TrustPolicySpec {
		return workspaceapi.TrustPolicySpec{
			RequireSignature: required,
			Cosign:           workspaceapi.CosignTrust{PublicKeys: []string{"not a PEM public key"}},
		}
	}
	f := newPlugins(t, nil, nil)
	node := addPlugin(t, f.reg, "node", plugin.ArtifactType)
	f.sandboxes.objects[ws1].Annotations = listOf(entry("node", "registry.test/plugins/node@"+node.manifest, true))
	f.policy.spec, f.policy.found = broken(true), true

	f.settle(t)
	s := f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, PluginFailed, s[0].State)
	assert.Equal(t, ReasonTrustPolicyUnreadable, s[0].Reason)
	assert.Contains(t, s[0].Message, "requires a signature and its signers cannot be read")
	assert.Equal(t, 0, f.reg.readsOf(node.usr), "a refused plugin's layers are not pulled")

	f.policy.spec = broken(false)
	f.now = f.now.Add(pluginRetry)
	f.settle(t)
	s = f.statuses(t, ws1)
	require.Len(t, s, 1)
	assert.Equal(t, PluginApplied, s[0].State, "a policy that requires no signature takes the plugin: %s", s[0].Message)
	assert.Contains(t, s[0].Message, "its signature not checked, since the TrustPolicy default's signers cannot be read")
}

// contended are Sandboxes whose first writes another writer comes before, or that cannot be read.
type contended struct {
	*fakeSandboxes
	conflicts int
	down      bool
}

func (c *contended) Sandbox(ctx context.Context, ref nodeapi.Sandbox) (SandboxObject, error) {
	if c.down {
		return SandboxObject{}, errors.New("no answer")
	}
	return c.fakeSandboxes.Sandbox(ctx, ref)
}

func (c *contended) SetAnnotation(ctx context.Context, ref nodeapi.Sandbox, rv, key string, value *string) (string, error) {
	if c.conflicts > 0 {
		c.conflicts--
		return "", ErrSandboxConflict
	}
	return c.fakeSandboxes.SetAnnotation(ctx, ref, rv, key, value)
}

func TestPlugins_AVMIsNotMadeWhileTheStatusOfTheOneBeforeStays(t *testing.T) {
	list := "[" + entry("node", "registry.test/plugins/node@"+testDigest, false) + "]"
	f := newPlugins(t, map[string]string{annotationPlugins: list}, nil)
	f.settle(t)
	f.statuses(t, ws1)
	api := &contended{fakeSandboxes: f.sandboxes, conflicts: 2}
	f.plugins.sandboxes = api
	pod := pod{Namespace: ws1.Namespace, Name: ws1.Name}

	require.NoError(t, f.plugins.begin(t.Context(), pod))
	assert.NotContains(t, f.sandboxes.objects[ws1].Annotations, AnnotationPluginsStatus, "written again after another's write")

	api.down = true
	assert.ErrorContains(t, f.plugins.begin(t.Context(), pod), "no answer")
	deletePod(t, f.client, "pod-1", "ctr-1")
	_, err := f.client.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-1b", SandboxId: "pod-1b", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	assert.Equal(t, codes.Unavailable, status.Code(err), "the kubelet tries again: %v", err)
	require.NoError(t, (*Plugins)(nil).begin(t.Context(), pod), "a node that merges none")
	api.down = false
	pod.Name = "none"
	assert.NoError(t, f.plugins.begin(t.Context(), pod))
}
