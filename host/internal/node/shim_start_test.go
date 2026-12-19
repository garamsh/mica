package node

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
)

// holdCall makes a hook that holds each call for the id given until release
// is closed, telling held when one is held.
func holdCall(id string) (hook func(string), held chan struct{}, release chan struct{}) {
	held, release = make(chan struct{}, 1), make(chan struct{})
	return func(got string) {
		if got != id {
			return
		}
		held <- struct{}{}
		<-release
	}, held, release
}

// createContainer creates pod-id's sandbox, started, and its container id,
// not started.
func createContainer(t *testing.T, api v1alpha1.ShimServiceClient, sandbox, id string) {
	t.Helper()
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: sandbox, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: sandbox})
	require.NoError(t, err)
	_, err = api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: id, SandboxId: sandbox, Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
}

// A VM that is slow to start holds back no other container's call, and its
// own container cannot be deleted or started again meanwhile.
func TestAStartingVMHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("ctr-2")
	rt.onStart = hook
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	createContainer(t, api, "pod-2", "ctr-2")

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-2"})
		started <- err
	}()
	<-held
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	st, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err, "another container's call is answered while the VM starts")
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: "ctr-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting container is not deleted")
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "ctr-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting container is not started twice")

	close(release)
	require.NoError(t, <-started, "the control: the held Start succeeds")
	st, err = api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
}

// A Kill while the VM starts ends the container: the Start is refused and the
// VM started for it is stopped.
func TestAKillWhileTheVMStartsStopsIt(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("ctr-1")
	rt.onStart = hook
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	createContainer(t, api, "pod-1", "ctr-1")

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1"})
		started <- err
	}()
	<-held
	_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", Signal: 9})
	require.NoError(t, err)
	close(release)
	assert.Equal(t, codes.FailedPrecondition, status.Code(<-started))
	assert.Equal(t, uint32(137), waitFor(t, api, "ctr-1", "").GetExit().GetStatus())
	assert.Eventually(t, func() bool { return rt.state("ctr-1") == v1alpha2.MachineState_MACHINE_STATE_STOPPED }, 5*time.Second, 10*time.Millisecond, "the VM started for the killed container is stopped")
}

// A Delete of a process that never ran wakes its waiters, which are told it
// is gone, for a container and for an exec.
func TestDeleteWakesTheWaitersOfAProcessThatNeverRan(t *testing.T) {
	rt := newFakeRuntime()
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess)})
	require.NoError(t, err)
	createContainer(t, api, "pod-2", "ctr-2")

	for _, c := range []struct{ container, exec string }{{"ctr-1", "e1"}, {"ctr-2", ""}} {
		waited := make(chan error, 1)
		go func() {
			_, err := api.Wait(t.Context(), &v1alpha1.WaitRequest{ContainerId: c.container, ExecId: c.exec})
			waited <- err
		}()
		select {
		case err := <-waited:
			t.Fatalf("%s/%s: the Wait ended before the Delete: %v", c.container, c.exec, err)
		case <-time.After(50 * time.Millisecond):
		}
		_, err := api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: c.container, ExecId: c.exec})
		require.NoError(t, err)
		select {
		case err := <-waited:
			assert.Equal(t, codes.NotFound, status.Code(err), "%s/%s", c.container, c.exec)
		case <-time.After(2 * time.Second):
			t.Fatalf("%s/%s: the Wait still waits after the Delete", c.container, c.exec)
		}
	}
}

// A Delete while the container's image is pulled leaves no VM behind: the VM
// made after it is deleted and the Create is refused.
func TestADeleteWhileTheImageIsPulledLeavesNoVM(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("registry.example/ws/base")
	rt.onPull = hook
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)

	created := make(chan error, 1)
	go func() {
		_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "ctr-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_CONTAINER, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
		created <- err
	}()
	<-held
	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: "ctr-1"})
	require.NoError(t, err)
	close(release)
	assert.Equal(t, codes.Aborted, status.Code(<-created))
	assert.Contains(t, rt.callsMade(), "CreateMachine ctr-1", "the setup: the VM was made after the Delete")
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_UNSPECIFIED, rt.state("ctr-1"), "no VM is left without its container")
}
