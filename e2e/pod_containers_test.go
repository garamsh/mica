//go:build e2e_real

package e2e_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A Pod-form Machine runs an init container, a main container and a sidecar the way the node
// agent drives them for a Pod of one VM (ADR 0193, the MULTI scenarios of multi-container/v1): the
// init container runs to its end before the main container and the sidecar start; the containers
// share an emptyDir volume, each seeing what the others wrote; a command runs in the container the
// request names, and one with no container runs in the guest's own root; an image volume is
// mounted read-only; every container's process and every command in it runs as the image's user
// when the request names none; and the Machine paused and resumed keeps both containers running.
func TestE2E_APodFormMachineRunsAnInitContainerAMainContainerAndASidecarOverSharedVolumes(t *testing.T) {
	n := startNode(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	n.arm(t)
	// The image's configuration names a user, and no container's request names one.
	pulled := n.pullEntryAs(t, "multi", "65532:65532", nil, layer(dir("srv"), file("srv/seed", "from the image volume")))

	req := createRequest("pod", "")
	req.Pod = &v1alpha2.PodForm{Volumes: []*v1alpha2.Volume{
		{Name: "shared"},
		{Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: pulled.Digest},
	}}
	n.runMachine(t, ctx, req)

	container := func(name string, command ...string) *v1alpha2.CreateContainerRequest {
		return &v1alpha2.CreateContainerRequest{
			MachineId: "pod", RequestId: "create-" + name, Name: name, KubernetesName: name,
			ImageDigest: pulled.Digest, Command: append([]string{"/bin/entry"}, command...),
			Mounts: []*v1alpha2.ContainerMount{
				{Volume: "shared", Path: "/shared"},
				{Volume: "data", Path: "/data"},
			},
		}
	}
	start := func(name string) {
		t.Helper()
		// A start that does not answer in two minutes is a hang, and fails the test while the
		// failure still prints the logs of the daemon and of the guest's console.
		startCtx, cancelStart := context.WithTimeout(ctx, startTimeout)
		defer cancelStart()
		_, err := n.client.StartContainer(startCtx, &v1alpha2.StartContainerRequest{MachineId: "pod", Name: name})
		require.NoError(t, err, "start %s", name)
	}
	await := func(name string, want v1alpha2.ContainerState) *v1alpha2.Container {
		t.Helper()
		deadline := time.Now().Add(2 * time.Minute)
		for {
			m, err := n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "pod"})
			require.NoError(t, err)
			for _, c := range m.Machine.Containers {
				if c.Name == name && c.State == want {
					return c
				}
			}
			require.True(t, time.Now().Before(deadline), "container %s reaches %s", name, want)
			time.Sleep(50 * time.Millisecond)
		}
	}
	execIn := func(name, id string, command ...string) (string, int32) {
		t.Helper()
		_, err := n.client.Exec(ctx, &v1alpha2.ExecRequest{MachineId: "pod", Container: name, ExecId: id, RequestId: "exec-" + id, Command: command})
		require.NoError(t, err, "exec %s in %q", id, name)
		stream, err := n.client.ReadExecOutput(ctx, &v1alpha2.ReadExecOutputRequest{MachineId: "pod", Container: name, ExecId: id})
		require.NoError(t, err)
		var out strings.Builder
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				require.Fail(t, "the output of "+id+" ends with no record", out.String())
			}
			require.NoError(t, err)
			out.Write(msg.GetChunk().GetData())
			if rec := msg.GetRecord(); rec != nil {
				// A command that never started has no exit code, which reads as 0.
				if rec.GetStatus() != v1alpha2.ExecStatus_EXEC_STATUS_EXITED {
					return out.String() + rec.GetStatus().String() + ": " + rec.GetReason(), -1
				}
				return out.String(), rec.GetExitCode()
			}
		}
	}

	// The init container runs to its end first.
	_, err := n.client.CreateContainer(ctx, container("setup", "append", "/shared/order", "init"))
	require.NoError(t, err)
	start("setup")
	done := await("setup", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
	assert.EqualValues(t, 0, done.GetExit().GetExitCode(), "the init container ends with 0")

	// Then the sidecar and the main container start, one after the other.
	for _, name := range []string{"sidecar", "main"} {
		req := container(name, "append-wait", "/shared/order", name)
		if name == "main" {
			req.AdditionalGids = []uint32{0, 4000}
		}
		_, err := n.client.CreateContainer(ctx, req)
		require.NoError(t, err)
		start(name)
		await(name, v1alpha2.ContainerState_CONTAINER_STATE_RUNNING)
	}
	require.Eventually(t, func() bool {
		out, code := execIn("main", "order-"+time.Now().Format("150405.000000"), "/bin/entry", "cat", "/shared/order")
		return code == 0 && out == "init\nsidecar\nmain\n"
	}, time.Minute, time.Second, "the init container wrote before the sidecar and the main container")

	// Every process runs as the image's user: the init container's wrote /shared/order, each
	// container's process is PID 1 of its own PID namespace, and a command runs as it too.
	out, code := execIn("main", "init-owner", "/bin/entry", "stat", "/shared/order")
	require.EqualValues(t, 0, code, out)
	assert.Contains(t, out, "uid=65532 gid=65532", "the init container ran as the image's user")
	for _, name := range []string{"sidecar", "main"} {
		out, code := execIn(name, name+"-pid1", "/bin/entry", "cat", "/proc/1/status")
		require.EqualValues(t, 0, code, out)
		assert.Contains(t, out, "Uid:\t65532\t65532\t65532\t65532\n", "%s's process runs as the image's user", name)
		assert.Contains(t, out, "Gid:\t65532\t65532\t65532\t65532\n", "%s's process runs as the image's group", name)
		out, code = execIn(name, name+"-id", "/bin/entry", "id")
		require.EqualValues(t, 0, code, out)
		assert.Equal(t, "uid=65532 gid=65532\n", out, "a command in %s runs as the image's user", name)
	}

	// A container has the additional groups its request names, root's among them, and a command
	// that names no user has them too. A container whose request names none has none.
	for id, command := range map[string]string{"main-groups": "/proc/1/status", "main-exec-groups": "/proc/self/status"} {
		out, code = execIn("main", id, "/bin/entry", "cat", command)
		require.EqualValues(t, 0, code, out)
		assert.Contains(t, out, "Groups:\t0 4000 \n", "main's %s", id)
	}
	out, code = execIn("sidecar", "sidecar-groups", "/bin/entry", "cat", "/proc/1/status")
	require.EqualValues(t, 0, code, out)
	assert.NotContains(t, out, "4000", "another container's groups are not the sidecar's")

	// The emptyDir is one directory to every container, and the guest's own root has none of it.
	out, code = execIn("sidecar", "shared-write", "/bin/entry", "append", "/shared/note", "from the sidecar")
	require.EqualValues(t, 0, code, out)
	out, code = execIn("main", "shared-read", "/bin/entry", "cat", "/shared/note")
	require.EqualValues(t, 0, code, out)
	assert.Equal(t, "from the sidecar\n", out, "the main container reads what the sidecar wrote in the emptyDir")
	_, code = execIn("", "guest-root", "/bin/entry", "cat", "/shared/note")
	assert.NotEqual(t, int32(0), code, "a command with no container runs in the guest's own root, which has no /shared")

	// The image volume is the image's files, read-only.
	out, code = execIn("main", "image-read", "/bin/entry", "cat", "/data/srv/seed")
	require.EqualValues(t, 0, code, out)
	assert.Equal(t, "from the image volume", out)
	_, code = execIn("main", "image-write", "/bin/entry", "append", "/data/srv/seed", "x")
	assert.NotEqual(t, int32(0), code, "a write to a read-only image volume fails")

	// A pause and a resume keep both containers running and the volume as it was.
	_, err = n.client.PauseMachine(ctx, &v1alpha2.PauseMachineRequest{MachineId: "pod"})
	require.NoError(t, err)
	_, err = n.client.ResumeMachine(ctx, &v1alpha2.ResumeMachineRequest{MachineId: "pod"})
	require.NoError(t, err)
	await("sidecar", v1alpha2.ContainerState_CONTAINER_STATE_RUNNING)
	await("main", v1alpha2.ContainerState_CONTAINER_STATE_RUNNING)
	out, code = execIn("main", "after-resume", "/bin/entry", "cat", "/shared/note")
	require.EqualValues(t, 0, code, out)
	assert.Equal(t, "from the sidecar\n", out, "the emptyDir holds what it held before the pause")
	out, code = execIn("sidecar", "sidecar-after-resume", "/bin/entry", "echo", "alive")
	require.EqualValues(t, 0, code, out)
	assert.Equal(t, "alive\n", out)
}
