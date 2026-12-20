package node

import (
	"context"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/nodeapi"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/trust"
	"github.com/garamsh/mvmd/lib/workspaceapi"
)

// fakeTemplates answers one annotation set for every SandboxTemplate.
type fakeTemplates struct{ annotations map[string]string }

func (f fakeTemplates) SandboxTemplate(context.Context, string, string) (TemplateObject, error) {
	return TemplateObject{Annotations: f.annotations}, nil
}

// A Sandbox of an annotated template boots while the node has no snapshot of
// it, after which the node boots the template once in a Machine of its own,
// snapshots it when ready and ends it. Later Sandboxes are restored from that
// snapshot, each given the hostname of its own Pod, which mvmd turns into a
// new identity; a warm pool's waits on the node's disk with no VM until its
// claim takes the pool label off, then is restored the same way, and the
// template snapshot outlives both (ADR 0172).
func TestTemplateSnapshotRestoresEachSandboxWithANewIdentity(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	fromTemplate := map[string]string{annotationTemplateRef: "base"}
	pool := nodeapi.Sandbox{Namespace: "team-a", Name: "ws-pool"}
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		{Namespace: "team-a", Name: "ws-1"}: {ResourceVersion: "1", Annotations: fromTemplate},
		{Namespace: "team-a", Name: "ws-2"}: {ResourceVersion: "1", Annotations: fromTemplate},
		pool:                                {ResourceVersion: "1", Annotations: fromTemplate, Labels: map[string]string{labelWarmPool: "h"}},
	}}
	templates := NewTemplates(shim, sandboxes, fakeTemplates{map[string]string{workspaceapi.AnnotationTemplateSnapshot: "true"}}, TemplateOptions{}, slog.New(slog.DiscardHandler))
	ctx := t.Context()

	startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
	assert.Contains(t, rt.callsMade(), "StartMachine c-1", "the first Sandbox boots")
	templates.pass(ctx)
	require.Len(t, shim.recs.Templates, 1)
	var key string
	for k := range shim.recs.Templates {
		key = k
	}
	id := templateID(key)
	boot := id + bootSnapshotSuffix
	assert.Equal(t, []string{"CreateMachine " + id, "StartMachine " + id, "SnapshotMachine " + id + " " + boot, "RestoreMachine " + id + " " + boot, "SnapshotMachine " + id + " " + id},
		filterCalls(rt.callsMade(), id, "CreateMachine", "StartMachine", "SnapshotMachine", "RestoreMachine"),
		"the boot's snapshot is restored once, with a new identity, and snapshotted again once ready (ADR 0181)")
	require.Contains(t, rt.restores, id)
	assert.Equal(t, id, rt.restores[id].GetHostname(), "a new identity, so the handler's mvmd records the pages the guest touches")
	assert.Contains(t, rt.callsMade(), "DeleteSnapshot "+boot, "the boot's snapshot goes once the second exists")
	assert.NotContains(t, rt.heldSnapshots(), boot)
	assert.False(t, rt.exists(id), "the template's own Machine is ended once snapshotted")
	assert.Equal(t, rt.created["c-1"].GetCommand(), rt.created[id].GetCommand(), "the template boots as its Sandboxes do")

	startPodNamed(t, shim, "sb-2", "c-2", "ws-2", "uid-2")
	require.Contains(t, rt.restores, "c-2", "a later Sandbox is restored, not booted")
	assert.Equal(t, id, rt.restores["c-2"].GetSnapshotId())
	assert.Equal(t, "ws-2", rt.restores["c-2"].GetHostname(), "with its own Pod's name as its new identity's hostname")

	startPodNamed(t, shim, "sb-p", "c-p", "ws-pool", "uid-p")
	assert.NotContains(t, rt.restores, "c-p-r1", "a warm pool's VM is not started")
	c := record(t, shim, "c-p")
	require.NotNil(t, c.Disk)
	assert.Equal(t, causeWarmPool, c.Disk.Cause)
	templates.pass(ctx)
	assert.NotContains(t, rt.restores, "c-p-r1", "nor while its Sandbox is still the pool's")

	delete(sandboxes.objects[pool].Labels, labelWarmPool)
	templates.pass(ctx)
	require.Contains(t, rt.restores, "c-p-r1", "a claim restores it")
	assert.Equal(t, "ws-pool", rt.restores["c-p-r1"].GetHostname())
	c = record(t, shim, "c-p")
	assert.Nil(t, c.Disk)
	assert.False(t, c.FromTemplate.Pooled)
	assert.Contains(t, rt.heldSnapshots(), id, "the template snapshot is the node's, not the woken container's")
}

// The key changes with anything a template's VM depends on: the image, the
// Guest Agent its Driver boots, its vCPUs, memory and root disk and the
// plugins baked into it, and a hostname
// is the Pod name's first DNS label.
func TestTemplateKeyAndHostname(t *testing.T) {
	proc := &ociProcess{Args: []string{"sleep", "infinity"}}
	job := templateJob{template: "ns/base", handler: testHandler, proc: proc, repository: "r", digest: "sha256:a"}
	info := &v1alpha2.GetRuntimeInfoResponse{Drivers: []*v1alpha2.DriverInfo{{Driver: &v1alpha2.Driver{Name: "firecracker", Version: "v1.17.0"}, GuestAgentDigest: "aa"}}}
	base, err := templateKey(job, info)
	require.NoError(t, err)
	other := job
	other.digest = "sha256:b"
	changed, err := templateKey(other, info)
	require.NoError(t, err)
	assert.NotEqual(t, base, changed, "another image")
	agent, err := templateKey(job, &v1alpha2.GetRuntimeInfoResponse{Drivers: []*v1alpha2.DriverInfo{{Driver: &v1alpha2.Driver{Name: "firecracker", Version: "v1.17.0"}, GuestAgentDigest: "bb"}}})
	require.NoError(t, err)
	assert.NotEqual(t, base, agent, "another Guest Agent")
	sized := job
	sized.size = machineSize{resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 30}, rootDiskBytes: 16 << 30}
	oneGi, err := templateKey(sized, info)
	require.NoError(t, err)
	sized.size.resources = &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 2 << 30}
	twoGi, err := templateKey(sized, info)
	require.NoError(t, err)
	assert.NotEqual(t, oneGi, twoGi, "another memory size")
	sized.size.resources = &v1alpha2.Resources{CpuCount: 2, MemoryBytes: 2 << 30}
	twoCPUs, err := templateKey(sized, info)
	require.NoError(t, err)
	assert.NotEqual(t, twoGi, twoCPUs, "another vCPU count")
	sized.size.rootDiskBytes = 32 << 30
	biggerDisk, err := templateKey(sized, info)
	require.NoError(t, err)
	assert.NotEqual(t, twoCPUs, biggerDisk, "another root disk size")
	digestOf := func(hex string) trust.Digest {
		d, err := trust.ParseDigest("sha256:" + strings.Repeat(hex, 64))
		require.NoError(t, err)
		return d
	}
	docker := readyPlugin{want: wantedPlugin{Name: "docker", Digest: digestOf("1")}}
	baked := job
	baked.baked = []readyPlugin{docker}
	withDocker, err := templateKey(baked, info)
	require.NoError(t, err)
	assert.NotEqual(t, base, withDocker, "a baked plugin")
	docker.want.Digest = digestOf("2")
	baked.baked = []readyPlugin{docker}
	newerDocker, err := templateKey(baked, info)
	require.NoError(t, err)
	assert.NotEqual(t, withDocker, newerDocker, "another digest of the baked plugin")
	again, err := templateKey(job, info)
	require.NoError(t, err)
	assert.Equal(t, base, again)

	assert.Equal(t, "ws-1", hostnameOf("ws-1"))
	assert.Equal(t, "a", hostnameOf("a.b.c"))
	long := "x" + string(slices.Repeat([]byte("-"), 70))
	assert.Equal(t, "x", hostnameOf(long), "cut to 63 bytes with no trailing hyphen")
}

// filterCalls keeps the calls of the named kinds on machine id, in order.
func filterCalls(calls []string, id string, kinds ...string) []string {
	var out []string
	for _, call := range calls {
		for _, kind := range kinds {
			if call == kind+" "+id || len(call) > len(kind)+len(id)+1 && call[:len(kind)+len(id)+2] == kind+" "+id+" " {
				out = append(out, call)
			}
		}
	}
	return out
}

// A template whose restore of its boot's snapshot fails keeps that snapshot
// as the template's, which restores without a page list (ADR 0181).
func TestTemplateSnapshotKeepsTheBootsSnapshotWhenItsPagesCannotBeRecorded(t *testing.T) {
	rt := newFakeRuntime()
	_, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	fromTemplate := map[string]string{annotationTemplateRef: "base"}
	sandboxes := &fakeSandboxes{objects: map[nodeapi.Sandbox]*SandboxObject{
		{Namespace: "team-a", Name: "ws-1"}: {ResourceVersion: "1", Annotations: fromTemplate},
		{Namespace: "team-a", Name: "ws-2"}: {ResourceVersion: "1", Annotations: fromTemplate},
	}}
	templates := NewTemplates(shim, sandboxes, fakeTemplates{map[string]string{workspaceapi.AnnotationTemplateSnapshot: "true"}}, TemplateOptions{}, slog.New(slog.DiscardHandler))
	startPodNamed(t, shim, "sb-1", "c-1", "ws-1", "uid-1")
	rt.mu.Lock()
	rt.restoreErr = v1alpha2.NewError(v1alpha2.OutcomeKind_OUTCOME_KIND_FAILED, "restore refused")
	rt.mu.Unlock()
	templates.pass(t.Context())
	require.Len(t, shim.recs.Templates, 1)
	var held *templateSnapshot
	var key string
	for k, v := range shim.recs.Templates {
		key, held = k, v
	}
	boot := templateID(key) + bootSnapshotSuffix
	assert.Equal(t, boot, held.Snapshot.ID)
	assert.Contains(t, rt.heldSnapshots(), boot)
	assert.NotContains(t, rt.callsMade(), "DeleteSnapshot "+boot)

	rt.mu.Lock()
	rt.restoreErr = nil
	rt.mu.Unlock()
	startPodNamed(t, shim, "sb-2", "c-2", "ws-2", "uid-2")
	require.Contains(t, rt.restores, "c-2")
	assert.Equal(t, boot, rt.restores["c-2"].GetSnapshotId(), "later Sandboxes are restored from it")
}
