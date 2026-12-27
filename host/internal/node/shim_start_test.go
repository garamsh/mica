package node

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/shimapi/v1alpha1"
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
// own sandbox cannot be deleted or started again meanwhile.
func TestAStartingVMHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-2")
	rt.set(func() { rt.onStart = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-2"})
		started <- err
	}()
	<-held
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	st, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err, "another container's call is answered while the VM starts")
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
	_, err = api.Delete(ctx, &v1alpha1.DeleteRequest{ContainerId: "pod-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting sandbox is not deleted")
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "pod-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting sandbox is not started twice")

	close(release)
	require.NoError(t, <-started, "the control: the held Start succeeds")
	st, err = api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "pod-2"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
}

// A Kill while the VM starts ends the container: the Start is refused and the
// VM started for it is stopped.
func TestAKillWhileTheVMStartsStopsIt(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-1")
	rt.set(func() { rt.onStart = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-1"})
		started <- err
	}()
	<-held
	_, err = api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-1", Signal: 9})
	require.NoError(t, err)
	close(release)
	assert.Equal(t, codes.FailedPrecondition, status.Code(<-started))
	assert.Equal(t, uint32(137), waitFor(t, api, "pod-1", "").GetExit().GetStatus())
	assert.Eventually(t, func() bool { return rt.state("pod-1") == v1alpha2.MachineState_MACHINE_STATE_STOPPED }, 5*time.Second, 10*time.Millisecond, "the VM started for the killed container is stopped")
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

// A Delete while the container's image is pulled leaves no container behind:
// the Create is refused and the runtime is not asked to create it.
func TestADeleteWhileTheImageIsPulledLeavesNoContainer(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("registry.example/ws/base")
	rt.set(func() { rt.onPull = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	ctx := t.Context()
	_, err := api.Create(ctx, &v1alpha1.CreateRequest{ContainerId: "pod-1", SandboxId: "pod-1", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	_, err = api.Start(ctx, &v1alpha1.StartRequest{ContainerId: "pod-1"})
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
	assert.Contains(t, rt.callsMade(), "CreateContainer pod-1 ctr-1", "the setup: the container was made after the Delete")
	assert.Contains(t, rt.callsMade(), "DeleteContainer pod-1 ctr-1", "what was made is deleted")
}

// A VM restored from a template snapshot holds back no other container's
// call while it restores. The control is the held Start, which succeeds as a
// restore once released.
func TestARestoreFromATemplateHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-2")
	rt.set(func() { rt.onRestore = hook })
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	_, err := api.Create(t.Context(), &v1alpha1.CreateRequest{ContainerId: "pod-2", SandboxId: "pod-2", Kind: v1alpha1.ContainerKind_CONTAINER_KIND_SANDBOX, Bundle: t.TempDir(), RuntimeHandler: testHandler, Spec: []byte(testSpec)})
	require.NoError(t, err)
	rt.mu.Lock()
	rt.snapshots["tpl"] = "pod-1"
	rt.mu.Unlock()
	shim.mu.Lock()
	shim.recs.Containers["pod-2"].FromTemplate = &templateStart{Key: "k", Snapshot: snapshotRef{ID: "tpl", Digest: fakeDigest("tpl")}, Hostname: "ws-2"}
	shim.mu.Unlock()

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-2"})
		started <- err
	}()
	<-held
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	st, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: "ctr-1"})
	require.NoError(t, err, "another container's call is answered while the VM restores")
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())

	close(release)
	require.NoError(t, <-started, "the control: the held Start succeeds")
	rt.mu.Lock()
	restore := rt.restores["pod-2"]
	rt.mu.Unlock()
	require.NotNil(t, restore, "the setup: the container is restored from the template")
	assert.Equal(t, "tpl", restore.GetSnapshotId())
	assert.Equal(t, "ws-2", restore.GetHostname())
}

// Two waiters woken by a process's exit answer that exit even when a Delete
// takes the process before they look at it again. The control, a process a
// Delete took before it ever ran answering not-found, is
// TestDeleteWakesTheWaitersOfAProcessThatNeverRan.
func TestWaitersOfAnExitedProcessGetItsExitAfterADelete(t *testing.T) {
	rt := newFakeRuntime()
	path, shim := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")

	type answer struct {
		resp *v1alpha1.WaitResponse
		err  error
	}
	answers := make(chan answer, 2)
	for range 2 {
		go func() {
			resp, err := api.Wait(t.Context(), &v1alpha1.WaitRequest{ContainerId: "ctr-1"})
			answers <- answer{resp, err}
		}()
	}
	time.Sleep(100 * time.Millisecond) // both waiters wait on the process
	// The exit and the Delete's taking of the process under one hold of the
	// records' lock, so neither waiter looks between them.
	shim.mu.Lock()
	c := shim.recs.Containers["ctr-1"]
	require.Equal(t, statusRunning, c.Proc.Status, "the setup: the process runs")
	shim.stop("ctr-1", "", c.Proc, 7)
	delete(shim.recs.Containers, "ctr-1")
	shim.mu.Unlock()

	for range 2 {
		a := <-answers
		require.NoError(t, a.err)
		assert.Equal(t, uint32(7), a.resp.GetExit().GetStatus())
	}
}

// answeredMeanwhile checks that another container's call is answered while
// a call to micad is held.
func answeredMeanwhile(t *testing.T, api v1alpha1.ShimServiceClient, other string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	st, err := api.State(ctx, &v1alpha1.StateRequest{ContainerId: other})
	require.NoError(t, err, "another container's call is answered while micad's answer is waited on")
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
}

// A Delete whose VM is slow to end holds back no other container's call,
// and its own sandbox cannot be started or deleted again meanwhile.
func TestADeleteHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-2")
	rt.set(func() { rt.onDelete = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	createContainer(t, api, "pod-2", "ctr-2")
	_, err := api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-2"})
	require.NoError(t, err)
	_, err = api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "pod-2", Signal: 9})
	require.NoError(t, err)
	waitFor(t, api, "pod-2", "")

	deleted := make(chan error, 1)
	go func() {
		_, err := api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-2"})
		deleted <- err
	}()
	<-held
	answeredMeanwhile(t, api, "ctr-1")
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "pod-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a sandbox being deleted is not started")
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "pod-2"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a sandbox being deleted is not deleted twice")

	close(release)
	require.NoError(t, <-deleted, "the control: the held Delete succeeds")
	_, err = api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "pod-2"})
	assert.Equal(t, codes.NotFound, status.Code(err))
	assert.Contains(t, rt.callsMade(), "DeleteMachine pod-2")
}

// An exec slow to start holds back no other container's call, and cannot be
// started twice or deleted meanwhile.
func TestAnExecStartHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-1")
	rt.set(func() { rt.onExec = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	startPod(t, api, "pod-2", "ctr-2")
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess)})
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
		started <- err
	}()
	<-held
	answeredMeanwhile(t, api, "ctr-2")
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting exec is not started twice")
	_, err = api.Delete(t.Context(), &v1alpha1.DeleteRequest{ContainerId: "ctr-1", ExecId: "e1"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err), "a starting exec is not deleted")

	close(release)
	require.NoError(t, <-started, "the control: the held Start succeeds")
	st, err := api.State(t.Context(), &v1alpha1.StateRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.Status_STATUS_RUNNING, st.GetStatus())
}

// A Kill while an exec starts ends it: the Start is refused and the command
// started for it is killed.
func TestAKillWhileAnExecStartsKillsIt(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-1")
	rt.set(func() { rt.onExec = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess)})
	require.NoError(t, err)

	started := make(chan error, 1)
	go func() {
		_, err := api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
		started <- err
	}()
	<-held
	_, err = api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", ExecId: "e1", Signal: 9})
	require.NoError(t, err)
	close(release)
	assert.Equal(t, codes.FailedPrecondition, status.Code(<-started))
	assert.Equal(t, uint32(137), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
	assert.Eventually(t, func() bool {
		return slices.ContainsFunc(rt.callsMade(), func(c string) bool { return strings.HasPrefix(c, "SignalExec e1-") })
	}, 5*time.Second, 10*time.Millisecond, "the command started for the killed exec is killed")
}

// A Kill whose signal to an exec is slow to be answered holds back no other
// container's call.
func TestASignalToAnExecHoldsNoOtherContainerBack(t *testing.T) {
	rt := newFakeRuntime()
	hook, held, release := holdCall("pod-1")
	rt.set(func() { rt.onSignal = hook })
	path, _ := serveShim(t, filepath.Join(t.TempDir(), "state.json"), rt, rt.serve(t))
	api := shimClient(t, path)
	startPod(t, api, "pod-1", "ctr-1")
	startPod(t, api, "pod-2", "ctr-2")
	_, err := api.Exec(t.Context(), &v1alpha1.ExecRequest{ContainerId: "ctr-1", ExecId: "e1", Process: []byte(sleepProcess)})
	require.NoError(t, err)
	_, err = api.Start(t.Context(), &v1alpha1.StartRequest{ContainerId: "ctr-1", ExecId: "e1"})
	require.NoError(t, err)

	killed := make(chan error, 1)
	go func() {
		_, err := api.Kill(t.Context(), &v1alpha1.KillRequest{ContainerId: "ctr-1", ExecId: "e1", Signal: 15})
		killed <- err
	}()
	<-held
	answeredMeanwhile(t, api, "ctr-2")
	close(release)
	require.NoError(t, <-killed, "the control: the held Kill succeeds")
	assert.Equal(t, uint32(143), waitFor(t, api, "ctr-1", "e1").GetExit().GetStatus())
}
