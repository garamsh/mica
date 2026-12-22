package forward_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
	"github.com/garamsh/mvmd/shim/internal/forward"
)

func connect(t *testing.T, fake *shimapifake.Fake) *forward.Forwarder {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f, err := forward.Connect(ctx, forward.Config{RuntimeHandler: "mvmd-light", Socket: shimapifake.Serve(t, fake)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// writeBundle writes a bundle whose config.json carries the annotations and
// cgroups path, and answers its directory.
func writeBundle(t *testing.T, annotations map[string]string, cgroupsPath string) string {
	t.Helper()
	spec := map[string]any{
		"ociVersion":  "1.2.0",
		"process":     map[string]any{"args": []string{"/pause"}},
		"annotations": annotations,
		"linux":       map[string]any{"cgroupsPath": cgroupsPath},
	}
	data, err := json.Marshal(spec)
	require.NoError(t, err)
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), data, 0o600))
	return dir
}

const podCgroup = "kubepods-besteffort-pod0a1b.slice:cri-containerd:pod-1"

func createSandbox(t *testing.T, f *forward.Forwarder, id string) string {
	t.Helper()
	dir := writeBundle(t, map[string]string{
		"io.kubernetes.cri.container-type": "sandbox",
		"io.kubernetes.cri.sandbox-id":     id,
	}, podCgroup)
	_, err := f.Create(t.Context(), forward.CreateTask{ID: id, Bundle: dir})
	require.NoError(t, err)
	return dir
}

func TestCreate_SandboxCarriesBundleCgroupAndHandler(t *testing.T) {
	fake := shimapifake.New()
	f := connect(t, fake)
	dir := writeBundle(t, map[string]string{
		"io.kubernetes.cri.container-type": "sandbox",
		"io.kubernetes.cri.sandbox-id":     "pod-1",
	}, podCgroup)
	_, err := f.Create(t.Context(), forward.CreateTask{
		ID:     "pod-1",
		Bundle: dir,
		Rootfs: []forward.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Stdio:  forward.Stdio{Stdout: "/run/fifo/out", Stderr: "/run/fifo/err"},
	})
	require.NoError(t, err)

	req, ok := fake.Created("pod-1")
	require.True(t, ok)
	assert.Equal(t, v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, req.GetKind())
	assert.Equal(t, "pod-1", req.GetSandboxId())
	assert.Equal(t, podCgroup, req.GetCgroupPath())
	assert.Equal(t, "mvmd-light", req.GetRuntimeHandler())
	assert.Equal(t, dir, req.GetBundle())
	written, err := os.ReadFile(filepath.Join(dir, "config.json"))
	require.NoError(t, err)
	assert.Equal(t, written, req.GetSpec(), "the spec goes whole")
	require.Len(t, req.GetRootfs(), 1)
	assert.Equal(t, "overlay", req.GetRootfs()[0].GetType())
	assert.Equal(t, []string{"ro"}, req.GetRootfs()[0].GetOptions())
	assert.Equal(t, "/run/fifo/out", req.GetStdio().GetStdout())
	assert.Equal(t, "/run/fifo/err", req.GetStdio().GetStderr())
}

func TestCreate_ContainerNamesItsSandbox(t *testing.T) {
	fake := shimapifake.New()
	f := connect(t, fake)
	createSandbox(t, f, "pod-1")
	dir := writeBundle(t, map[string]string{
		"io.kubernetes.cri.container-type": "container",
		"io.kubernetes.cri.sandbox-id":     "pod-1",
	}, "kubepods-besteffort-pod0a1b.slice:cri-containerd:app-1")
	_, err := f.Create(t.Context(), forward.CreateTask{ID: "app-1", Bundle: dir})
	require.NoError(t, err)

	req, ok := fake.Created("app-1")
	require.True(t, ok)
	assert.Equal(t, v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, req.GetKind())
	assert.Equal(t, "pod-1", req.GetSandboxId())
}

func TestCreate_UnannotatedBundleIsItsOwnSandbox(t *testing.T) {
	fake := shimapifake.New()
	f := connect(t, fake)
	_, err := f.Create(t.Context(), forward.CreateTask{ID: "ctr-run", Bundle: writeBundle(t, nil, "")})
	require.NoError(t, err)
	req, ok := fake.Created("ctr-run")
	require.True(t, ok)
	assert.Equal(t, v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, req.GetKind())
	assert.Equal(t, "ctr-run", req.GetSandboxId())
}

func TestCreate_RefusesBundle(t *testing.T) {
	tests := []struct {
		name        string
		annotations map[string]string
	}{
		{"a container without its sandbox", map[string]string{"io.kubernetes.cri.container-type": "container"}},
		{"an unknown container type", map[string]string{"io.kubernetes.cri.container-type": "init"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := shimapifake.New()
			f := connect(t, fake)
			_, err := f.Create(t.Context(), forward.CreateTask{ID: "c1", Bundle: writeBundle(t, tt.annotations, "")})
			require.ErrorIs(t, err, forward.ErrInvalid)
			_, held := fake.Created("c1")
			assert.False(t, held)
		})
	}
}

func TestCreate_RefusesMalformedConfig(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte("{"), 0o600))
	_, err := connect(t, shimapifake.New()).Create(t.Context(), forward.CreateTask{ID: "c1", Bundle: dir})
	require.ErrorIs(t, err, forward.ErrInvalid)
}

func TestLifecycle_ForwardsEachCall(t *testing.T) {
	f := connect(t, shimapifake.New())
	ctx := t.Context()
	createSandbox(t, f, "pod-1")
	state, err := f.State(ctx, "pod-1", "")
	require.NoError(t, err)
	assert.Equal(t, forward.StatusCreated, state.Status)

	pid, err := f.Start(ctx, "pod-1", "")
	require.NoError(t, err)
	assert.NotZero(t, pid)

	require.NoError(t, f.Exec(ctx, forward.ExecProcess{ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{"args":["sh"]}`), Stdio: forward.Stdio{Terminal: true}}))
	execPID, err := f.Start(ctx, "pod-1", "e1")
	require.NoError(t, err)
	state, err = f.State(ctx, "pod-1", "e1")
	require.NoError(t, err)
	assert.Equal(t, forward.StatusRunning, state.Status)
	assert.Equal(t, execPID, state.Pid)
	assert.True(t, state.Stdio.Terminal)

	require.NoError(t, f.Kill(ctx, "pod-1", "", uint32(syscall.SIGKILL), true))
	exit, err := f.Wait(ctx, "pod-1", "e1")
	require.NoError(t, err)
	assert.Equal(t, uint32(137), exit.Status)
	assert.False(t, exit.At.IsZero())

	state, err = f.State(ctx, "pod-1", "")
	require.NoError(t, err)
	assert.Equal(t, forward.StatusStopped, state.Status)
	require.NotNil(t, state.Exit)
	assert.Equal(t, uint32(137), state.Exit.Status)

	deletedPID, deletedExit, err := f.Delete(ctx, "pod-1", "")
	require.NoError(t, err)
	assert.Equal(t, pid, deletedPID)
	require.NotNil(t, deletedExit)
	assert.Equal(t, uint32(137), deletedExit.Status)
}

func TestExec_ForwardsProcessAndStdio(t *testing.T) {
	fake := shimapifake.New()
	f := connect(t, fake)
	createSandbox(t, f, "pod-1")
	_, err := f.Start(t.Context(), "pod-1", "")
	require.NoError(t, err)
	require.NoError(t, f.Exec(t.Context(), forward.ExecProcess{
		ContainerID: "pod-1", ExecID: "e1", Spec: []byte(`{"args":["sh"]}`),
		Stdio: forward.Stdio{Stdin: "/run/fifo/in", Terminal: true},
	}))
	req, ok := fake.Registered("pod-1", "e1")
	require.True(t, ok)
	assert.JSONEq(t, `{"args":["sh"]}`, string(req.GetProcess()))
	assert.Equal(t, "/run/fifo/in", req.GetStdio().GetStdin())
	assert.True(t, req.GetStdio().GetTerminal())
}

func TestErrors_TranslateNodeAgentCodes(t *testing.T) {
	f := connect(t, shimapifake.New())
	ctx := t.Context()
	_, err := f.State(ctx, "absent", "")
	require.ErrorIs(t, err, forward.ErrNotFound)

	dir := createSandbox(t, f, "pod-1")
	_, err = f.Create(ctx, forward.CreateTask{ID: "pod-1", Bundle: dir})
	require.ErrorIs(t, err, forward.ErrAlreadyExists)

	_, err = f.Start(ctx, "pod-1", "")
	require.NoError(t, err)
	_, err = f.Start(ctx, "pod-1", "")
	require.ErrorIs(t, err, forward.ErrFailedPrecondition)

	err = f.Kill(ctx, "pod-1", "", 0, false)
	require.ErrorIs(t, err, forward.ErrInvalid)
}

func TestConnect_RefusesNodeAgentWithoutVersion(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err := forward.Connect(ctx, forward.Config{RuntimeHandler: "mvmd-light", Socket: shimapifake.Serve(t, shimapifake.NewServing("v1alpha2"))})
	require.Error(t, err)
}
