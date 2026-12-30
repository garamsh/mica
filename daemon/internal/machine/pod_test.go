package machine_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/daemon/internal/machine/memory"
)

var podCaps = append([]machine.Capability{machine.CapabilitySnapshot}, hotplugAndResize...)

// podSpec is a Pod-form Machine of one disk volume and one image volume of the
// test image.
func podSpec() machine.Spec {
	spec := baseSpec()
	spec.Image = ""
	spec.Pod = &machine.PodSpec{Volumes: []machine.Volume{
		{Name: "shared", Medium: machine.VolumeDisk},
		{Name: "data", Medium: machine.VolumeImage, Image: image},
	}}
	return spec
}

// podRunning creates and starts a Pod-form Machine.
func (e *env) podRunning(t *testing.T, id machine.MachineID, spec machine.Spec) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.svc.Create(ctx, id, request(id), spec))
	require.NoError(t, e.svc.Start(ctx, id))
}

func (e *env) containerOf(t *testing.T, id machine.MachineID, name string) machine.Container {
	t.Helper()
	m, err := e.svc.Inspect(context.Background(), id)
	require.NoError(t, err)
	for _, c := range m.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the Machine %s has no container %q", id, name)
	return machine.Container{}
}

func (e *env) createContainer(t *testing.T, id machine.MachineID, name string) {
	t.Helper()
	require.NoError(t, e.svc.CreateContainer(context.Background(), id, machine.RequestID("req-"+name), machine.ContainerSpec{Name: name, KubernetesName: name, Image: image}))
}

func TestPodForm_StartsOnItsRootDiskAloneAndRunsNothing(t *testing.T) {
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())

	boots := e.guest.Boots("p")
	require.Len(t, boots, 1)
	require.NotNil(t, boots[0].Pod, "the boot description is of the Pod form")
	assert.Empty(t, boots[0].ImageUUID, "no image is booted")
	assert.Empty(t, boots[0].Run.Command, "nothing runs until a container is created")
	require.Len(t, boots[0].Pod.Volumes, 2)
	assert.Equal(t, machine.VolumeImage, boots[0].Pod.Volumes[1].Medium)
	assert.NotEmpty(t, boots[0].Pod.Volumes[1].ImageUUID, "an image volume is named to the guest by its EROFS")
	assert.Empty(t, e.requireState(t, "p", machine.StateRunning).Containers)
}

func TestPodForm_StartIsRefusedOnAnAgentWithoutContainers(t *testing.T) {
	e := newEnv(podCaps...)
	e.guest.SetAgent(machine.GuestAgent{Version: "old", Features: []string{machine.FeatureTerminal}})
	ctx := context.Background()
	require.NoError(t, e.svc.Create(ctx, "p", request("p"), podSpec()))

	err := e.svc.Start(ctx, "p")
	require.ErrorIs(t, err, machine.ErrFailed)
	assert.ErrorContains(t, err, machine.FeatureContainers, "the refusal names the feature the agent lacks")
	m := e.requireState(t, "p", machine.StateStopped)
	assert.Contains(t, m.FailureReason, machine.FeatureContainers, "the Machine records why it did not boot")
}

func TestContainers_AttachTheirImageOnceAndReleaseItWithTheLastOne(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	spec := podSpec()
	spec.Pod.Volumes = spec.Pod.Volumes[:1] // no image volume: the containers alone hold the image
	e.podRunning(t, "p", spec)

	e.createContainer(t, "p", "web")
	e.createContainer(t, "p", "sidecar")
	m := e.requireState(t, "p", machine.StateRunning)
	require.Len(t, m.Images, 1, "two containers of one image attach it once")
	assert.Len(t, e.guest.Created("p"), 2)
	assert.Equal(t, m.Images[0].UUID, e.guest.Created("p")[0].ImageUUID, "the guest is told the EROFS the image is attached as")

	err := e.catalog.RemoveImage(ctx, image)
	require.ErrorIs(t, err, machine.ErrPreconditionFailed, "an image a Machine's container holds is not removed")

	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "web"))
	assert.Len(t, e.requireState(t, "p", machine.StateRunning).Images, 1, "the image stays while a container uses it")
	require.ErrorIs(t, e.catalog.RemoveImage(ctx, image), machine.ErrPreconditionFailed)

	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "sidecar"))
	assert.Empty(t, e.requireState(t, "p", machine.StateRunning).Images, "the last container releases the image")
	require.NoError(t, e.catalog.RemoveImage(ctx, image), "an image no Machine holds is removed")
}

// The guest is told the user a container's process runs as: the container's
// own, else its image's, as it is told the entrypoint's.
func TestContainers_TheGuestIsToldTheUserTheProcessRunsAs(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.images.ProvideWith(image, machine.LocatedImage{UUID: "u", Run: machine.ImageRun{Entrypoint: []string{"/ep"}, User: "65532:65532"}})
	spec := podSpec()
	spec.Pod.Volumes = spec.Pod.Volumes[:1]
	e.podRunning(t, "p", spec)

	e.createContainer(t, "p", "image-user")
	require.NoError(t, e.svc.CreateContainer(ctx, "p", "req-own", machine.ContainerSpec{Name: "own-user", KubernetesName: "own-user", Image: image, User: "1000:0", AdditionalGIDs: []uint32{0, 2000}}))

	created := e.guest.Created("p")
	require.Len(t, created, 2)
	assert.Equal(t, "65532:65532", created[0].Run.User, "a container that names no user runs as its image's")
	assert.Equal(t, "1000:0", created[1].Run.User, "a container's own user replaces its image's")
	assert.Equal(t, []uint32{0, 2000}, created[1].Run.AdditionalGIDs, "the guest is told the process's additional groups")
	assert.Empty(t, created[0].Run.AdditionalGIDs, "and none for a container that names none")
}

func TestContainers_DeleteOnAPausedMachineKeepsTheImageAttachedAndRecorded(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	spec := podSpec()
	spec.Pod.Volumes = spec.Pod.Volumes[:1]
	e.podRunning(t, "p", spec)
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.Pause(ctx, "p"))

	err := e.svc.DeleteContainer(ctx, "p", "web")
	require.ErrorIs(t, err, machine.ErrPreconditionFailed, "a paused guest cannot release the image")
	m := e.requireState(t, "p", machine.StatePaused)
	assert.Len(t, m.Images, 1, "the record still lists the image the VMM holds")
	assert.Len(t, m.Containers, 1)
}

func TestContainers_AnImageVolumeKeepsItsImageHeld(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())

	require.ErrorIs(t, e.catalog.RemoveImage(ctx, image), machine.ErrPreconditionFailed, "a Machine's image volume holds the image")
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "web"))
	assert.Len(t, e.requireState(t, "p", machine.StateRunning).Images, 1, "the volume keeps the image after the container goes")
}

func TestContainers_LifecycleAndExit(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	assert.Equal(t, machine.ContainerCreated, e.containerOf(t, "p", "web").State)

	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	web := e.containerOf(t, "p", "web")
	assert.Equal(t, machine.ContainerRunning, web.State)
	assert.False(t, web.StartedAt.IsZero())

	require.ErrorIs(t, e.svc.DeleteContainer(ctx, "p", "web"), machine.ErrPreconditionFailed, "a container that runs is not deleted")
	require.ErrorIs(t, e.svc.StartContainer(ctx, "p", "absent"), machine.ErrNotFound)

	require.NoError(t, e.svc.StopContainer(ctx, "p", "web", 0, 0))
	web = e.containerOf(t, "p", "web")
	assert.Equal(t, machine.ContainerExited, web.State)
	require.NotNil(t, web.Exit)
	assert.EqualValues(t, 15, web.Exit.TermSignal, "signal 0 is SIGTERM")
}

// followingGuest reads a process's output as the guest agent does: the stream
// follows the output and ends with the record only once the process has ended,
// so a read of a running process does not return while it runs.
type followingGuest struct{ *memory.Guest }

func (g followingGuest) ReadExecOutput(ctx context.Context, id machine.MachineID, exec machine.ExecID, read machine.OutputRead, send func(machine.OutputChunk) error) (machine.ExecRecord, error) {
	for {
		record, err := g.Guest.ReadExecOutput(ctx, id, exec, read, func(machine.OutputChunk) error { return nil })
		if err != nil || record.Status != machine.ExecStarted {
			return record, err
		}
		select {
		case <-ctx.Done():
			return machine.ExecRecord{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestContainers_ARunningContainerIsStartedAndInspectedWhileItRuns(t *testing.T) {
	e := newEnv(podCaps...)
	e.svc = machine.NewService(e.driver, e.sup, e.net, e.disks, e.images, e.snaps, followingGuest{e.guest}, e.clock, e.store, e.permit, machine.NewUIDs(machine.UIDRange{First: 1000, Count: 256}), e.events, machine.WithKernels(memory.Kernels()), machine.WithDiskSnapshots(e.dsnaps), machine.WithCatalog(e.catalog))
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	m, err := e.svc.Inspect(ctx, "p")
	require.NoError(t, err, "an Inspect answers while a container runs")
	require.Len(t, m.Containers, 1)
	assert.Equal(t, machine.ContainerRunning, m.Containers[0].State)

	// The process ends of itself, and the next look records it.
	e.guest.Finish(machine.ExecID("p\x00web\x00entrypoint"), 3)
	m, err = e.svc.Inspect(ctx, "p")
	require.NoError(t, err)
	assert.Equal(t, machine.ContainerExited, m.Containers[0].State)
	require.NotNil(t, m.Containers[0].Exit)
	assert.EqualValues(t, 3, m.Containers[0].Exit.ExitCode)
}

func TestContainers_AnEndedContainersOutputIsReadWhileItsMachineRuns(t *testing.T) {
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "init")
	require.NoError(t, e.svc.StartContainer(t.Context(), "p", "init"))
	process := machine.ExecID("p\x00init\x00entrypoint")
	e.guest.Emit(process, machine.OutputStdout, "0 1000\n")
	e.guest.Finish(process, 3)
	require.Equal(t, machine.ContainerExited, e.containerOf(t, "p", "init").State, "its end is recorded before its output is first read")

	in := machine.WithContainer(t.Context(), "init")
	read := func(after, tail uint64) string {
		var out strings.Builder
		record, err := e.svc.ReadExecOutput(in, "p", "entrypoint", after, tail, func(c machine.OutputChunk) error {
			_, err := out.Write(c.Data)
			return err
		})
		require.NoError(t, err)
		assert.Equal(t, machine.ExecExited, record.Status)
		assert.EqualValues(t, 3, record.ExitCode)
		return out.String()
	}
	out := read(0, 0)
	assert.Equal(t, "0 1000\n", out)
	out = read(0, 5)
	assert.Equal(t, "1000\n", out)
	out = read(7, 0)
	assert.Empty(t, out, "a read goes on after what an earlier one gave")

	e.guest.FailAt("read-exec-output", machine.ErrGuestUnreachable)
	out = read(0, 0)
	assert.Empty(t, out, "the guest that holds it does not answer, and the end stands")
	e.guest.FailAt("read-exec-output", nil)

	require.NoError(t, e.svc.Stop(t.Context(), "p", 0))
	out = read(0, 0)
	assert.Empty(t, out, "the guest that held it is gone, and the end stands")
	require.NoError(t, e.svc.Start(t.Context(), "p"))
	out = read(0, 0)
	assert.Empty(t, out, "the next guest holds none of it, and the end stands")
}

func TestContainers_AMachineThatStopsEndsThemWith255AndKeepsThem(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	e.createContainer(t, "p", "idle")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))

	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	web := e.containerOf(t, "p", "web")
	assert.Equal(t, machine.ContainerExited, web.State)
	require.NotNil(t, web.Exit)
	assert.EqualValues(t, machine.ExitUnderneath, web.Exit.ExitCode)
	idle := e.containerOf(t, "p", "idle")
	assert.Equal(t, machine.ContainerExited, idle.State, "a container that never started is ended too")
	require.NotNil(t, idle.Exit)
	assert.Equal(t, machine.ExecNotStarted, idle.Exit.Status)

	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "web"), "a container of a Stopped Machine is deleted without the guest")
}

func TestContainers_AMachineThatRestartsRestartsAContainerOnItsKeptLayer(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	web := machine.WithContainer(ctx, "web")
	require.NoError(t, e.svc.WriteFile(web, "p", "/data/kept", nil, strings.NewReader("written")))

	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	require.NoError(t, e.svc.Start(ctx, "p"))
	require.Equal(t, machine.ContainerExited, e.containerOf(t, "p", "web").State, "the container does not start by itself")

	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	got := e.containerOf(t, "p", "web")
	assert.Equal(t, machine.ContainerRunning, got.State)
	assert.Nil(t, got.Exit, "the end of the earlier run is not the new run's")
	assert.True(t, got.EndedAt.IsZero())
	var read bytes.Buffer
	require.NoError(t, e.svc.ReadFile(web, "p", "/data/kept", func(b []byte) error { read.Write(b); return nil }))
	assert.Equal(t, "written", read.String(), "what the container wrote is in its writable layer still")

	t.Run("a container that exited of itself before the restart is not restarted", func(t *testing.T) {
		e := newEnv(podCaps...)
		e.podRunning(t, "p", podSpec())
		e.createContainer(t, "p", "setup")
		require.NoError(t, e.svc.StartContainer(ctx, "p", "setup"))
		require.NoError(t, e.svc.StopContainer(ctx, "p", "setup", 0, 0))
		require.NoError(t, e.svc.Stop(ctx, "p", 0))
		require.NoError(t, e.svc.Start(ctx, "p"))

		requireKind(t, e.svc.StartContainer(ctx, "p", "setup"), machine.ErrPreconditionFailed)
		assert.Len(t, e.guest.Created("p"), 1, "it is not made again in the guest")
	})

	t.Run("a container that exited in a guest that kept running is not restarted", func(t *testing.T) {
		require.NoError(t, e.svc.StopContainer(ctx, "p", "web", 0, 0))
		requireKind(t, e.svc.StartContainer(ctx, "p", "web"), machine.ErrPreconditionFailed)
		assert.Equal(t, machine.ContainerExited, e.containerOf(t, "p", "web").State)
	})
}

func TestContainers_ADeletedContainerOfARestartedMachineLeavesNoLayer(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	web := machine.WithContainer(ctx, "web")
	require.NoError(t, e.svc.WriteFile(web, "p", "/data/kept", nil, strings.NewReader("written")))
	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	require.NoError(t, e.svc.Start(ctx, "p"))
	_, kept := e.guest.ContainerFile("p", "web", "/data/kept")
	require.True(t, kept, "the layer outlives the restart")

	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "web"))
	_, kept = e.guest.ContainerFile("p", "web", "/data/kept")
	assert.False(t, kept)
}

func TestContainers_AContainerDeletedOnAStoppedMachineLeavesNoLayerAtTheNextStart(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	web := machine.WithContainer(ctx, "web")
	require.NoError(t, e.svc.WriteFile(web, "p", "/data/kept", nil, strings.NewReader("written")))
	require.NoError(t, e.svc.Stop(ctx, "p", 0))

	require.NoError(t, e.svc.DeleteContainer(ctx, "p", "web"))
	m, err := e.svc.Inspect(ctx, "p")
	require.NoError(t, err)
	assert.Equal(t, []string{"web"}, m.DeletedLayers, "the layer waits for a guest to remove it")

	require.NoError(t, e.svc.Start(ctx, "p"))
	_, kept := e.guest.ContainerFile("p", "web", "/data/kept")
	assert.False(t, kept, "the boot removed the layer")
	m, err = e.svc.Inspect(ctx, "p")
	require.NoError(t, err)
	assert.Empty(t, m.DeletedLayers)
}

func TestContainers_ARestartedDaemonKeepsThem(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")

	svc := e.reopened(t)
	m, err := svc.Inspect(ctx, "p")
	require.NoError(t, err)
	require.Len(t, m.Containers, 1)
	assert.Equal(t, "web", m.Containers[0].Name)
	assert.Equal(t, image, m.Containers[0].Image)
	require.Len(t, m.Images, 1, "the image the containers hold is in the record")
	require.NotNil(t, m.Pod)
	assert.Len(t, m.Pod.Volumes, 2)
}

func TestContainers_ASnapshotKeepsThemAndARestoreRunsBoth(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	e.podRunning(t, "p", podSpec())
	e.createContainer(t, "p", "web")
	e.createContainer(t, "p", "api")
	require.NoError(t, e.svc.StartContainer(ctx, "p", "web"))
	require.NoError(t, e.svc.StartContainer(ctx, "p", "api"))

	require.NoError(t, e.svc.Snapshot(ctx, "p", "snap", "r-snap"))
	require.NoError(t, e.svc.RestoreSnapshot(ctx, "q", "r-q", "snap", e.requireState(t, "p", machine.StateRunning).Policy))

	restored := e.requireState(t, "q", machine.StateRunning)
	require.Len(t, restored.Containers, 2, "the restored Machine has both containers")
	for _, c := range restored.Containers {
		assert.Equal(t, machine.ContainerRunning, c.State, c.Name)
		assert.Equal(t, image, c.Image, c.Name)
	}
	assert.Len(t, restored.Images, 1, "the restore attached the image again")
	assert.Equal(t, restored.Pod, e.requireState(t, "p", machine.StateRunning).Pod)

	snap, _, err := e.snaps.Get(ctx, "snap")
	require.NoError(t, err)
	assert.Len(t, snap.Containers, 2, "the snapshot's record carries the containers")
	assert.Len(t, snap.Images, 1, "and the images attached")

	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	require.NoError(t, e.svc.Stop(ctx, "q", 0))
	require.NoError(t, e.svc.Delete(ctx, "p"))
	require.NoError(t, e.svc.Delete(ctx, "q"))
	require.ErrorIs(t, e.catalog.RemoveImage(ctx, image), machine.ErrPreconditionFailed, "a snapshot that records the image holds it")
}

func TestPodForm_ASharedProcessNamespaceIsBootedAfterARestartAndARestore(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	spec := podSpec()
	spec.Pod.ShareProcessNamespace = true
	e.podRunning(t, "p", spec)
	shares := func(id machine.MachineID, boot int) bool {
		boots := e.guest.Boots(id)
		require.Len(t, boots, boot, "the setup: boots of %s", id)
		require.NotNil(t, boots[boot-1].Pod)
		return boots[boot-1].Pod.ShareProcessNamespace
	}
	require.True(t, shares("p", 1))

	require.NoError(t, e.svc.Stop(ctx, "p", 0))
	svc := e.reopened(t)
	require.NoError(t, svc.Start(ctx, "p"))
	assert.True(t, shares("p", 2), "after a restart of the daemon and the Machine")

	require.NoError(t, svc.Snapshot(ctx, "p", "snap", "r-snap"))
	m, err := svc.Inspect(ctx, "p")
	require.NoError(t, err)
	require.NoError(t, svc.RestoreSnapshot(ctx, "q", "r-q", "snap", m.Policy))
	require.NoError(t, svc.Stop(ctx, "q", 0))
	require.NoError(t, svc.Start(ctx, "q"))
	assert.True(t, shares("q", 1), "at the restored Machine's first boot of its own")
}

// The process of a container that exited may have left others in its cgroup, so
// a SIGKILL reaches the guest and the record of the exit stands.
func TestContainers_ASIGKILLOfAnExitedContainerReachesTheGuest(t *testing.T) {
	ctx := context.Background()
	e := newEnv(podCaps...)
	spec := podSpec()
	spec.Pod.Volumes = spec.Pod.Volumes[:1]
	e.podRunning(t, "p", spec)
	const name = "web"
	e.createContainer(t, "p", name)
	require.NoError(t, e.svc.StartContainer(ctx, "p", name))
	require.NoError(t, e.svc.StopContainer(ctx, "p", name, 15, 0))
	calls := e.guest.Calls("stop-container")

	require.NoError(t, e.svc.StopContainer(ctx, "p", name, 15, 0))
	assert.Equal(t, calls, e.guest.Calls("stop-container"), "a signal that is not SIGKILL reaches no exited container")
	require.NoError(t, e.svc.StopContainer(ctx, "p", name, 9, 0))
	assert.Equal(t, calls+1, e.guest.Calls("stop-container"))
}
