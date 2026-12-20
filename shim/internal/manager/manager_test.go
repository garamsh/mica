package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	"github.com/containerd/containerd/v2/pkg/protobuf/proto"
	"github.com/containerd/typeurl/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/shim/internal/forward"
	"github.com/garamsh/mvmd/shim/internal/task"
)

func writeSpec(t *testing.T, annotations map[string]string) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"ociVersion": "1.2.0", "annotations": annotations})
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestGroupOf_SharesOneShimPerPod(t *testing.T) {
	group, err := groupOf("app-1", writeSpec(t, map[string]string{sandboxAnnotation: "pod-1"}))
	require.NoError(t, err)
	assert.Equal(t, "pod-1", group)

	// Control: a container no Pod names gets a shim of its own.
	group, err = groupOf("ctr-run", writeSpec(t, nil))
	require.NoError(t, err)
	assert.Equal(t, "ctr-run", group)
}

func TestStop_WithoutSavedConfigHasNothingOnTheNodeAgent(t *testing.T) {
	st, err := stop(t.Context(), t.TempDir(), "pod-1")
	require.NoError(t, err)
	assert.Equal(t, int(killed), st.ExitStatus)
	assert.Zero(t, st.Pid)
}

func TestStop_KillsAndDeletesOnTheSavedNodeAgent(t *testing.T) {
	fake := shimapifake.New()
	cfg := forward.Config{RuntimeHandler: "mvmd-light", Socket: shimapifake.Serve(t, fake)}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fwd, err := forward.Connect(ctx, cfg)
	require.NoError(t, err)
	defer fwd.Close()

	bundle := filepath.Dir(writeSpec(t, nil))
	_, err = fwd.Create(ctx, forward.CreateTask{ID: "pod-1", Bundle: bundle})
	require.NoError(t, err)
	pid, err := fwd.Start(ctx, "pod-1", "")
	require.NoError(t, err)
	require.NoError(t, forward.SaveConfig(filepath.Join(bundle, task.BundleConfig), cfg))

	st, err := stop(ctx, bundle, "pod-1")
	require.NoError(t, err)
	assert.Equal(t, int(pid), st.Pid)
	assert.Equal(t, 128+int(syscall.SIGKILL), st.ExitStatus)
	_, ok := fake.Created("pod-1")
	assert.False(t, ok, "the container is deleted on the node agent")

	// A second delete finds nothing there and still answers.
	st, err = stop(ctx, bundle, "pod-1")
	require.NoError(t, err)
	assert.Zero(t, st.Pid)
}

func TestInfo_AnswersTheRuntimeAndItsOptions(t *testing.T) {
	info, err := Manager{}.Info(t.Context(), bytes.NewReader(nil))
	require.NoError(t, err)
	assert.Equal(t, RuntimeType, info.GetName())
	assert.NotEmpty(t, info.GetVersion().GetVersion())
	assert.Nil(t, info.GetOptions())

	opts, err := typeurl.MarshalAnyToProto(&runtimeoptions.Options{ConfigPath: "/usr/local/share/mvmd/shim/mvmd-light.json"})
	require.NoError(t, err)
	data, err := proto.Marshal(opts)
	require.NoError(t, err)
	info, err = Manager{}.Info(t.Context(), bytes.NewReader(data))
	require.NoError(t, err)
	got, err := typeurl.UnmarshalAny(info.GetOptions())
	require.NoError(t, err)
	assert.Equal(t, "/usr/local/share/mvmd/shim/mvmd-light.json", got.(*runtimeoptions.Options).GetConfigPath())
}

// Stop reads the saved configuration in the directory containerd runs delete
// in, the container's bundle, whatever that directory is named.
func TestStop_ReadsTheBundleDeleteRunsIn(t *testing.T) {
	fake := shimapifake.New()
	cfg := forward.Config{RuntimeHandler: "mvmd-light", Socket: shimapifake.Serve(t, fake)}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fwd, err := forward.Connect(ctx, cfg)
	require.NoError(t, err)
	defer fwd.Close()

	bundle := filepath.Dir(writeSpec(t, nil))
	_, err = fwd.Create(ctx, forward.CreateTask{ID: "pod-1", Bundle: bundle})
	require.NoError(t, err)
	pid, err := fwd.Start(ctx, "pod-1", "")
	require.NoError(t, err)
	require.NoError(t, forward.SaveConfig(filepath.Join(bundle, task.BundleConfig), cfg))
	t.Chdir(bundle)

	st, err := Manager{}.Stop(ctx, "pod-1")
	require.NoError(t, err)
	assert.Equal(t, int(pid), st.Pid, "the container on the node agent is the one stopped")
	_, ok := fake.Created("pod-1")
	assert.False(t, ok, "the container is deleted on the node agent")
}
