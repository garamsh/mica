// Package shimapitest is the shim API's conformance suite. It runs against
// any implementation through the API alone: the in-memory shimapifake and
// the node agent each pass it. lib/shimapi/conformance.md maps each
// requirement of docs/architecture/shim-api.md to the scenario that checks it.
package shimapitest

import (
	"context"
	"fmt"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/shimapi"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// Config is what the suite needs of the implementation under test.
type Config struct {
	// Socket is the Unix socket the implementation serves the shim API on.
	Socket string
	// Bundle answers an absolute bundle directory for a new container.
	Bundle func(t *testing.T) string
	// RuntimeHandler is the containerd runtime handler the containers run
	// under.
	RuntimeHandler string
	// Spec is the OCI runtime specification every container is created with,
	// JSON. Its process runs until it is signalled.
	Spec []byte
	// Process is the OCI process every exec runs, JSON. It runs until it is
	// signalled.
	Process []byte
}

// Run runs every scenario.
func Run(t *testing.T, c Config) {
	t.Run("Info", func(t *testing.T) { Info(t, c) })
	t.Run("Lifecycle", func(t *testing.T) { Lifecycle(t, c) })
	t.Run("Exec", func(t *testing.T) { Exec(t, c) })
	t.Run("KillAll", func(t *testing.T) { KillAll(t, c) })
	t.Run("Refusals", func(t *testing.T) { Refusals(t, c) })
	t.Run("Invalid", func(t *testing.T) { Invalid(t, c) })
}

// client dials the socket without the library's client-side validation, so
// the implementation's own refusals are what the scenarios see.
func client(t *testing.T, c Config) v1alpha1.ShimServiceClient {
	t.Helper()
	conn, err := grpc.NewClient("unix://"+c.Socket, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return v1alpha1.NewShimServiceClient(conn)
}

var serial atomic.Uint64

func unique(prefix string) string {
	return fmt.Sprintf("%s-%d-%d", prefix, time.Now().UnixNano(), serial.Add(1))
}

func sandboxRequest(t *testing.T, c Config, id string) *v1alpha1.CreateRequest {
	return &v1alpha1.CreateRequest{
		ContainerId:    id,
		SandboxId:      id,
		Kind:           v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX,
		Bundle:         c.Bundle(t),
		RuntimeHandler: c.RuntimeHandler,
		Spec:           c.Spec,
	}
}

// waitTimeout bounds a wait for an exit the scenario caused, so a process an
// implementation fails to end fails the scenario instead of hanging it.
const waitTimeout = 30 * time.Second

func wait(t *testing.T, api v1alpha1.ShimServiceClient, containerID, execID string) (*v1alpha1.WaitResponse, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), waitTimeout)
	defer cancel()
	return api.Wait(ctx, &v1alpha1.WaitRequest{ContainerId: containerID, ExecId: execID})
}

func requireCode(t *testing.T, want codes.Code, err error, msgAndArgs ...any) {
	t.Helper()
	require.Error(t, err, msgAndArgs...)
	require.Equal(t, want, status.Code(err), msgAndArgs...)
}

// startSandbox creates and starts a sandbox, and kills and deletes it when the
// test ends.
func startSandbox(t *testing.T, c Config, api v1alpha1.ShimServiceClient) string {
	t.Helper()
	id := unique("sandbox")
	_, err := api.Create(t.Context(), sandboxRequest(t, c, id))
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(t, api, id) })
	return id
}

func cleanup(t *testing.T, api v1alpha1.ShimServiceClient, id string) {
	ctx := t.Context()
	_, _ = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(syscall.SIGKILL), All: true})
	_, _ = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id})
}

// startContainer creates and starts a container of the sandbox, and kills and
// deletes it when the test ends.
func startContainer(t *testing.T, c Config, api v1alpha1.ShimServiceClient, sandbox string) string {
	t.Helper()
	id := unique("container")
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{
		ContainerId:    id,
		SandboxId:      sandbox,
		Kind:           v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER,
		Bundle:         c.Bundle(t),
		RuntimeHandler: c.RuntimeHandler,
		Spec:           c.Spec,
	})
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(t, api, id) })
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
	return id
}

// Info checks that the node agent answers the version this library speaks.
func Info(t *testing.T, c Config) {
	info, err := client(t, c).Info(t.Context(), &v1alpha1.InfoRequest{})
	require.NoError(t, err)
	assert.Contains(t, info.GetApiVersions(), shimapi.Version)
}

// Lifecycle checks a sandbox from create to delete: created, running with a
// pid, ended by SIGKILL with status 137 that wait and state both answer, and
// gone after delete.
func Lifecycle(t *testing.T, c Config) {
	api := client(t, c)
	ctx := t.Context()
	id := unique("lifecycle")
	req := sandboxRequest(t, c, id)
	created, err := api.Create(ctx, req)
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(t, api, id) })

	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_CREATED, state.GetStatus())
	assert.Equal(t, req.GetBundle(), state.GetBundle())

	started, err := api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
	assert.NotZero(t, started.GetPid())
	if created.GetPid() != 0 {
		assert.Equal(t, created.GetPid(), started.GetPid(), "the pid create answered")
	}
	state, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus())
	assert.Equal(t, started.GetPid(), state.GetPid())
	assert.Nil(t, state.GetExit(), "a running process has no exit")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(syscall.SIGKILL)})
	require.NoError(t, err)
	waited, err := wait(t, api, id, "")
	require.NoError(t, err)
	assert.Equal(t, uint32(137), waited.GetExit().GetStatus())
	assert.NotNil(t, waited.GetExit().GetExitedAt())

	state, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_STOPPED, state.GetStatus())
	assert.Equal(t, waited.GetExit().GetStatus(), state.GetExit().GetStatus())

	deleted, err := api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id})
	require.NoError(t, err)
	assert.Equal(t, started.GetPid(), deleted.GetPid())
	assert.Equal(t, uint32(137), deleted.GetExit().GetStatus())
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	requireCode(t, codes.NotFound, err, "state after delete")
}

// Exec checks an exec process in a container of a Pod from register to
// delete, and that an exec id is held once per container. It runs in a
// container and not in its sandbox, which runs no process of its own.
func Exec(t *testing.T, c Config) {
	api := client(t, c)
	ctx := t.Context()
	id := startContainer(t, c, api, startSandbox(t, c, api))
	exec := &v1alpha1.ExecRequest{ContainerId: id, ExecId: "exec-1", Process: c.Process}
	_, err := api.Exec(ctx, exec)
	require.NoError(t, err)
	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: id, ExecId: "exec-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_CREATED, state.GetStatus())

	_, err = api.Exec(ctx, exec)
	requireCode(t, codes.AlreadyExists, err, "the same exec id again")

	started, err := api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id, ExecId: "exec-1"})
	require.NoError(t, err)
	assert.NotZero(t, started.GetPid())
	state, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id, ExecId: "exec-1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus())

	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id, ExecId: "exec-1"})
	requireCode(t, codes.FailedPrecondition, err, "delete of a running exec")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, ExecId: "exec-1", Signal: uint32(syscall.SIGKILL)})
	require.NoError(t, err)
	waited, err := wait(t, api, id, "exec-1")
	require.NoError(t, err)
	assert.Equal(t, uint32(137), waited.GetExit().GetStatus())
	state, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "the container outlives its exec")

	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id, ExecId: "exec-1"})
	require.NoError(t, err)
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id, ExecId: "exec-1"})
	requireCode(t, codes.NotFound, err, "state of a deleted exec")
}

// KillAll checks a container in a sandbox, and that a kill with all ends the
// container's exec processes with it while the sandbox runs on.
func KillAll(t *testing.T, c Config) {
	api := client(t, c)
	ctx := t.Context()
	sandbox := startSandbox(t, c, api)
	id := startContainer(t, c, api, sandbox)
	_, err := api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: id, ExecId: "exec-1", Process: c.Process})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id, ExecId: "exec-1"})
	require.NoError(t, err)

	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: sandbox})
	requireCode(t, codes.FailedPrecondition, err, "delete of a sandbox a container still names")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(syscall.SIGKILL), All: true})
	require.NoError(t, err)
	for _, execID := range []string{"", "exec-1"} {
		waited, err := wait(t, api, id, execID)
		require.NoError(t, err, "wait for %q", execID)
		assert.Equal(t, uint32(137), waited.GetExit().GetStatus(), "exit of %q", execID)
	}
	state, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: sandbox})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, state.GetStatus(), "the sandbox runs on")

	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id})
	require.NoError(t, err)
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id, ExecId: "exec-1"})
	requireCode(t, codes.NotFound, err, "an exec goes with its container")
}

// Refusals checks the codes of calls the state does not allow.
func Refusals(t *testing.T, c Config) {
	api := client(t, c)
	ctx := t.Context()
	missing := unique("missing")
	_, err := api.Start(ctx, &v1alpha1.StartRequest{ContainerId: missing})
	requireCode(t, codes.NotFound, err, "start of an unknown container")
	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: missing, Signal: uint32(syscall.SIGKILL)})
	requireCode(t, codes.NotFound, err, "kill of an unknown container")
	_, err = wait(t, api, missing, "")
	requireCode(t, codes.NotFound, err, "wait of an unknown container")
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: missing})
	requireCode(t, codes.NotFound, err, "state of an unknown container")
	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: missing})
	requireCode(t, codes.NotFound, err, "delete of an unknown container")
	_, err = api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: missing, ExecId: "exec-1", Process: c.Process})
	requireCode(t, codes.NotFound, err, "exec in an unknown container")

	_, err = api.Create(ctx, &v1alpha1.CreateRequest{
		ContainerId:    unique("orphan"),
		SandboxId:      missing,
		Kind:           v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER,
		Bundle:         c.Bundle(t),
		RuntimeHandler: c.RuntimeHandler,
		Spec:           c.Spec,
	})
	requireCode(t, codes.FailedPrecondition, err, "a container whose sandbox is not held")

	id := unique("refusals")
	_, err = api.Create(ctx, sandboxRequest(t, c, id))
	require.NoError(t, err)
	t.Cleanup(func() { cleanup(t, api, id) })
	_, err = api.Create(ctx, sandboxRequest(t, c, id))
	requireCode(t, codes.AlreadyExists, err, "a second create of one id")
	_, err = api.Exec(ctx, &v1alpha1.ExecRequest{ContainerId: id, ExecId: "exec-1", Process: c.Process})
	requireCode(t, codes.FailedPrecondition, err, "exec in a container not running")

	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: id})
	requireCode(t, codes.FailedPrecondition, err, "a second start")
	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: id})
	requireCode(t, codes.FailedPrecondition, err, "delete of a running container")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(syscall.SIGKILL)})
	require.NoError(t, err)
	_, err = wait(t, api, id, "")
	require.NoError(t, err)
	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: uint32(syscall.SIGKILL)})
	requireCode(t, codes.NotFound, err, "kill of a finished process")
}

// Invalid checks that a malformed request is refused as invalid and changes
// nothing.
func Invalid(t *testing.T, c Config) {
	api := client(t, c)
	ctx := t.Context()
	bad := sandboxRequest(t, c, "not/an/id")
	bad.SandboxId = bad.GetContainerId()
	_, err := api.Create(ctx, bad)
	requireCode(t, codes.InvalidArgument, err, "a malformed container id")

	id := unique("invalid")
	other := sandboxRequest(t, c, id)
	other.SandboxId = unique("elsewhere")
	_, err = api.Create(ctx, other)
	requireCode(t, codes.InvalidArgument, err, "a sandbox naming another sandbox")
	_, err = api.State(ctx, &v1alpha1.StateRequest{ContainerId: id})
	requireCode(t, codes.NotFound, err, "an invalid create holds nothing")

	_, err = api.Kill(ctx, &v1alpha1.KillRequest{ContainerId: id, Signal: 0})
	requireCode(t, codes.InvalidArgument, err, "signal 0")
}
