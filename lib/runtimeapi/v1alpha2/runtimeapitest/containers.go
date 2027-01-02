package runtimeapitest

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// PodForm checks the Pod form of Create Machine (runtime-api.md, Pod-form Machines): a request
// that sets a field of the image form, or of the OS form, is rejected naming it, as are volumes
// that are not valid; a Pod-form Machine reports its volumes and root disk and no image; a repeat
// of the request is answered and one with other volumes conflicts; and it starts, stops and
// deletes as a Machine does.
func PodForm(t *testing.T, cfg Config) {
	if !cfg.Pods {
		t.Skip("the node does not serve the Pod form and the container calls (Config.Pods)")
	}
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(10), "the Pod form is release 10")
	r.arm()

	id := r.name("conf-pod")
	for field, mutate := range map[string]func(*v1alpha2.CreateMachineRequest){
		"image_digest": func(q *v1alpha2.CreateMachineRequest) { q.ImageDigest = cfg.ImageDigest },
		"command":      func(q *v1alpha2.CreateMachineRequest) { q.Command = []string{"x"} },
		"args":         func(q *v1alpha2.CreateMachineRequest) { q.Args = []string{"x"} },
		"env":          func(q *v1alpha2.CreateMachineRequest) { q.Env = []*v1alpha2.EnvVar{{Name: "A", Value: "b"}} },
		"user":         func(q *v1alpha2.CreateMachineRequest) { q.User = "1000" },
		"files": func(q *v1alpha2.CreateMachineRequest) {
			q.Files = []*v1alpha2.File{{Path: "/tmp/f", Content: []byte("x")}}
		},
		"working_dir": func(q *v1alpha2.CreateMachineRequest) { q.WorkingDir = "/tmp" },
		"probes": func(q *v1alpha2.CreateMachineRequest) {
			q.Probes = []*v1alpha2.Probe{{Name: "p", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 80}}}}
		},
		"os_boot": func(q *v1alpha2.CreateMachineRequest) { q.OsBoot = &v1alpha2.OsBoot{BootSet: "none"} },
	} {
		q := r.podRequest(id, nil)
		mutate(q)
		_, err := r.c.CreateMachine(r.ctx(), q)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a Pod-form Machine that sets "+field)
		assert.Contains(t, err.Error(), field, "the refusal names the field")
	}
	for name, volumes := range map[string][]*v1alpha2.Volume{
		"a volume name that is not a DNS label": {{Name: "Not_A_Label"}},
		"a volume named twice":                  {{Name: "a"}, {Name: "a"}},
		"a medium that is none":                 {{Name: "a", Medium: 99}},
		"an image volume with no digest":        {{Name: "a", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE}},
		"an image volume with a size":           {{Name: "a", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: cfg.ImageDigest, SizeBytes: 1}},
		"a digest on a disk volume":             {{Name: "a", ImageDigest: cfg.ImageDigest}},
	} {
		_, err := r.c.CreateMachine(r.ctx(), r.podRequest(id, volumes))
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, name)
	}
	q := r.podRequest(id, nil)
	q.RootDiskBytes = 0
	_, err := r.c.CreateMachine(r.ctx(), q)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "a Pod-form Machine with no root disk")
	_, err = r.c.InspectMachine(r.ctx(), &v1alpha2.InspectMachineRequest{MachineId: id})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "a refused create leaves no Machine")

	_, err = r.c.CreateMachine(r.ctx(), r.podRequest(id, []*v1alpha2.Volume{{Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: absentLayer}}))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "an image volume of an image the node does not hold")

	volumes := []*v1alpha2.Volume{{Name: "scratch"}, {Name: "data", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: cfg.ImageDigest}, {Name: "cache", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY, SizeBytes: 16 << 20}}
	shared := r.podRequest(id, volumes)
	shared.Pod.ShareProcessNamespace = true
	resp, err := r.c.CreateMachine(r.ctx(), shared)
	require.NoError(t, err, "create a Pod-form Machine")
	t.Cleanup(func() { r.remove(id) })
	pod := resp.GetMachine()
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_CREATED.String(), pod.GetState().String())
	assert.Empty(t, pod.GetImageDigest(), "a Pod-form Machine has no image")
	assert.Equal(t, r.podRequest(id, nil).GetRootDiskBytes(), pod.GetRootDiskBytes())
	require.Len(t, pod.GetPod().GetVolumes(), 3, "the Machine reports its volumes")
	assert.Equal(t, "scratch", pod.GetPod().GetVolumes()[0].GetName())
	assert.Equal(t, v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY.String(), pod.GetPod().GetVolumes()[2].GetMedium().String())
	assert.EqualValues(t, 16<<20, pod.GetPod().GetVolumes()[2].GetSizeBytes())
	assert.Equal(t, cfg.ImageDigest, pod.GetPod().GetVolumes()[1].GetImageDigest(), "an image volume reports its image")
	assert.True(t, pod.GetPod().GetShareProcessNamespace(), "the Machine reports that its Pod shares a PID namespace")
	assert.Empty(t, pod.GetContainers())

	again, err := r.c.CreateMachine(r.ctx(), shared)
	require.NoError(t, err, "the same request again")
	assert.Equal(t, pod.GetId(), again.GetMachine().GetId())
	_, err = r.c.CreateMachine(r.ctx(), r.podRequest(id, volumes[:1]))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same Machine with other volumes")
	_, err = r.c.CreateMachine(r.ctx(), r.podRequest(id, volumes))
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "the same Machine with another share_process_namespace")

	started := r.start(id)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING.String(), started.GetState().String())
	assert.Empty(t, started.GetContainers(), "a Pod-form guest runs nothing until a container is created")
	r.stop(id)
	r.state(id, v1alpha2.MachineState_MACHINE_STATE_STOPPED, "stop")
}

// Containers checks the container calls and the container field of the guest calls (runtime-api.md,
// Pod-form Machines) on a Running Pod-form Machine: a container is created, started, stopped and
// deleted, and the Machine reports each with its state, exit and times; its process is the exec
// "entrypoint" of its own root, whose files and environment no other container and not the guest
// share; a name no container has is not found, and a container on an image-form Machine is
// rejected; a Machine that stops ends its containers with 255; and a snapshot of the Machine
// records them.
func Containers(t *testing.T, cfg Config) {
	if !cfg.Pods {
		t.Skip("the node does not serve the Pod form and the container calls (Config.Pods)")
	}
	r := begin(t, cfg)
	require.GreaterOrEqual(t, r.info().GetRelease(), uint32(10), "the container calls are release 10")
	r.arm()
	id := r.name("conf-containers")
	_, err := r.c.CreateMachine(r.ctx(), r.podRequest(id, []*v1alpha2.Volume{{Name: "shared"}}))
	require.NoError(t, err, "create a Pod-form Machine")
	t.Cleanup(func() { r.remove(id) })

	web := r.containerRequest(id, "web", "web")
	_, err = r.c.CreateContainer(r.ctx(), web)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "create a container on a Created Machine")
	r.start(id)

	for name, mutate := range map[string]func(*v1alpha2.CreateContainerRequest){
		"a name that is not of the form":     func(q *v1alpha2.CreateContainerRequest) { q.Name = "a/b" },
		"a Kubernetes name that is no label": func(q *v1alpha2.CreateContainerRequest) { q.KubernetesName = "Not A Label" },
		"an image that is no digest":         func(q *v1alpha2.CreateContainerRequest) { q.ImageDigest = "latest" },
		"a mount of a volume the Machine has not": func(q *v1alpha2.CreateContainerRequest) {
			q.Mounts = []*v1alpha2.ContainerMount{{Volume: "absent", Path: "/data"}}
		},
		"a mount path that is not absolute": func(q *v1alpha2.CreateContainerRequest) {
			q.Mounts = []*v1alpha2.ContainerMount{{Volume: "shared", Path: "data"}}
		},
		"a mount sub-path that leaves the volume": func(q *v1alpha2.CreateContainerRequest) {
			q.Mounts = []*v1alpha2.ContainerMount{{Volume: "shared", Path: "/data", SubPath: "../x"}}
		},
		"a capability that is no name": func(q *v1alpha2.CreateContainerRequest) { q.Capabilities = []string{"net_admin"} },
	} {
		q := r.containerRequest(id, "bad", "bad")
		mutate(q)
		_, err := r.c.CreateContainer(r.ctx(), q)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "create a container with "+name)
	}
	q := r.containerRequest(id, "bad", "bad")
	q.ImageDigest = absentLayer
	_, err = r.c.CreateContainer(r.ctx(), q)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "create a container of an image the node does not hold")
	assert.Empty(t, r.inspect(id).GetContainers(), "a refused create leaves no container")

	web.Env = []*v1alpha2.EnvVar{{Name: "ROLE", Value: "web"}}
	web.NoNewPrivileges, web.ReadOnlyRoot = true, true
	web.AdditionalGids = []uint32{0, 2000}
	web.Capabilities, web.CapabilitiesSet = nil, true // none kept, which is not the guest's default
	web.Mounts = []*v1alpha2.ContainerMount{{Volume: "shared", Path: "/data", SubPath: "web"}}
	web.Probes = []*v1alpha2.Probe{{Name: "up", Kind: &v1alpha2.Probe_Tcp{Tcp: &v1alpha2.TcpProbe{Port: 8080}}}}
	created, err := r.c.CreateContainer(r.ctx(), web)
	require.NoError(t, err, "create a container")
	require.Len(t, created.GetMachine().GetContainers(), 1)
	c := created.GetMachine().GetContainers()[0]
	assert.Equal(t, "web", c.GetName())
	assert.Equal(t, "web", c.GetKubernetesName())
	assert.Equal(t, cfg.ImageDigest, c.GetImageDigest())
	assert.Equal(t, v1alpha2.ContainerState_CONTAINER_STATE_CREATED.String(), c.GetState().String())
	assert.Nil(t, c.GetExit())
	assert.Nil(t, c.GetStartedAt())
	var probe *v1alpha2.ProbeResult
	for _, p := range created.GetMachine().GetProbes() {
		if p.GetContainer() == "web" && p.GetName() == "up" {
			probe = p
		}
	}
	assert.NotNil(t, probe, "the Machine reports the probe of the container, naming it")

	_, err = r.c.CreateContainer(r.ctx(), web)
	require.NoError(t, err, "the same request again")
	other := r.containerRequest(id, "web", "web")
	other.RequestId = "another-request"
	_, err = r.c.CreateContainer(r.ctx(), other)
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, "another request under the name of a container")

	_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "absent"})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "start a container the Machine has not")
	_, err = r.c.Exec(r.ctx(), &v1alpha2.ExecRequest{MachineId: id, Container: "web", ExecId: "early", RequestId: "early", Command: r.program("echo", "x")})
	r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec in a container that is not running")

	started, err := r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "web"})
	require.NoError(t, err, "start the container")
	assert.Equal(t, v1alpha2.ContainerState_CONTAINER_STATE_RUNNING.String(), started.GetMachine().GetContainers()[0].GetState().String())
	assert.NotNil(t, started.GetMachine().GetContainers()[0].GetStartedAt())
	_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "web"})
	require.NoError(t, err, "start a running container again")

	t.Run("root", func(t *testing.T) {
		out := r.containerExec(id, "web", "getenv-role", r.program("getenv", "ROLE"))
		assert.Equal(t, "web\n", out, "a command in the container has the container's environment")
		out = r.containerExec(id, "", "getenv-role-guest", r.program("getenv", "ROLE"))
		assert.Empty(t, out, "the guest's own root does not")

		in := "/tmp/" + r.name("conformance")
		require.NoError(t, r.containerWrite(id, "web", in, []byte("inside\n")), "write a file in the container")
		got, err := r.containerRead(id, "web", in)
		require.NoError(t, err)
		assert.Equal(t, "inside\n", string(got))
		_, err = r.containerRead(id, "", in)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "read the container's file in the guest's own root")
		require.NoError(t, r.containerWrite(id, "", in+".guest", []byte("outside\n")))
		_, err = r.containerRead(id, "web", in+".guest")
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "read the guest's file in the container")

		_, err = r.containerRead(id, "absent", in)
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "read in a container the Machine has not")
		_, err = r.c.Exec(r.ctx(), &v1alpha2.ExecRequest{MachineId: id, Container: "absent", ExecId: "x", RequestId: "x", Command: r.program("echo", "x")})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "exec in a container the Machine has not")
		_, err = r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: id, Container: "absent"})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "apply plugins in a container the Machine has not")
	})

	t.Run("image-form Machine", func(t *testing.T) {
		img := r.name("conf-containers-image")
		r.create(img)
		r.start(img)
		_, err := r.containerRead(img, "web", "/tmp/x")
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "read in a container of an image-form Machine")
		_, err = r.c.Exec(r.ctx(), &v1alpha2.ExecRequest{MachineId: img, Container: "web", ExecId: "x", RequestId: "x", Command: r.program("echo", "x")})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "exec in a container of an image-form Machine")
		_, err = r.c.ApplyPlugins(r.ctx(), &v1alpha2.ApplyPluginsRequest{MachineId: img, Container: "web"})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "apply plugins in a container of an image-form Machine")
		_, err = r.c.CreateContainer(r.ctx(), r.containerRequest(img, "web", "web"))
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "create a container on an image-form Machine")
	})

	t.Run("exit", func(t *testing.T) {
		quick := r.containerRequest(id, "quick", "quick")
		quick.Command = r.program("exit", "3")
		_, err := r.c.CreateContainer(r.ctx(), quick)
		require.NoError(t, err)
		_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "quick"})
		require.NoError(t, err)
		done := r.awaitContainer(id, "quick", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), done.GetExit().GetStatus().String())
		assert.EqualValues(t, 3, done.GetExit().GetExitCode(), "the container's exit is its process's")
		assert.NotNil(t, done.GetStartedAt())
		assert.NotNil(t, done.GetEndedAt())
		_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "quick"})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start a container that has exited")
		_, record := r.containerEntrypoint(id, "quick")
		assert.EqualValues(t, 3, record.GetExitCode(), "the exec entrypoint of an exited container is read as its end")
		_, err = r.c.DeleteContainer(r.ctx(), &v1alpha2.DeleteContainerRequest{MachineId: id, Name: "quick"})
		require.NoError(t, err, "delete a container that has exited")
		_, err = r.c.DeleteContainer(r.ctx(), &v1alpha2.DeleteContainerRequest{MachineId: id, Name: "quick"})
		require.NoError(t, err, "delete it again")
		assert.Len(t, r.inspect(id).GetContainers(), 1, "the deleted container is gone from the report")
	})

	t.Run("output of an ended container", func(t *testing.T) {
		brief := r.containerRequest(id, "brief", "brief")
		brief.Command = r.program("echo", "said")
		_, err := r.c.CreateContainer(r.ctx(), brief)
		require.NoError(t, err)
		_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "brief"})
		require.NoError(t, err)
		r.awaitContainer(id, "brief", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
		out, record := r.containerEntrypoint(id, "brief")
		assert.Equal(t, "said\n", out, "what a container printed before it ended is read after its end is reported")
		assert.Zero(t, record.GetExitCode())
		_, err = r.c.DeleteContainer(r.ctx(), &v1alpha2.DeleteContainerRequest{MachineId: id, Name: "brief"})
		require.NoError(t, err)
	})

	if r.capable(v1alpha2.Capability_CAPABILITY_SNAPSHOT) {
		t.Run("snapshot", func(t *testing.T) {
			snap := r.name("conf-containers-snap")
			_, err := r.c.SnapshotMachine(r.ctx(), &v1alpha2.SnapshotMachineRequest{MachineId: id, SnapshotId: snap, RequestId: "req-" + snap})
			require.NoError(t, err, "snapshot a Pod-form Machine")
			t.Cleanup(func() { _, _ = r.c.DeleteSnapshot(r.ctx(), &v1alpha2.DeleteSnapshotRequest{SnapshotId: snap}) })
			restored := r.name("conf-containers-restored")
			resp, err := r.c.RestoreMachine(r.ctx(), &v1alpha2.RestoreMachineRequest{MachineId: restored, RequestId: "req-" + restored, SnapshotId: snap})
			require.NoError(t, err, "restore it")
			t.Cleanup(func() { r.remove(restored) })
			require.Len(t, resp.GetMachine().GetContainers(), 1, "the restored Machine has the snapshot's containers")
			got := resp.GetMachine().GetContainers()[0]
			assert.Equal(t, "web", got.GetName())
			assert.Equal(t, "web", got.GetKubernetesName())
			assert.Equal(t, cfg.ImageDigest, got.GetImageDigest())
			assert.Equal(t, v1alpha2.ContainerState_CONTAINER_STATE_RUNNING.String(), got.GetState().String())
			assert.Len(t, resp.GetMachine().GetPod().GetVolumes(), 1)
		})
	}

	t.Run("stop", func(t *testing.T) {
		_, err := r.c.DeleteContainer(r.ctx(), &v1alpha2.DeleteContainerRequest{MachineId: id, Name: "web"})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "delete a container that runs")
		_, err = r.c.StopContainer(r.ctx(), &v1alpha2.StopContainerRequest{MachineId: id, Name: "web", Signal: 99})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, "stop with a signal that is none")
		_, err = r.c.StopContainer(r.ctx(), &v1alpha2.StopContainerRequest{MachineId: id, Name: "absent"})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, "stop a container the Machine has not")
		_, err = r.c.StopContainer(r.ctx(), &v1alpha2.StopContainerRequest{MachineId: id, Name: "web", Signal: 15, GracePeriod: durationpb.New(grace)})
		require.NoError(t, err, "stop the container with SIGTERM")
		done := r.awaitContainer(id, "web", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
		assert.Equal(t, v1alpha2.ExecStatus_EXEC_STATUS_EXITED.String(), done.GetExit().GetStatus().String())
		assert.NotZero(t, done.GetExit().GetTermSignal()+done.GetExit().GetExitCode(), "a signal ended the process")
		_, err = r.c.Exec(r.ctx(), &v1alpha2.ExecRequest{MachineId: id, Container: "web", ExecId: "late", RequestId: "late", Command: r.program("echo", "x")})
		r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "exec in a container that has exited")
		_, err = r.c.StopContainer(r.ctx(), &v1alpha2.StopContainerRequest{MachineId: id, Name: "web"})
		require.NoError(t, err, "stop a container that has exited")
	})

	t.Run("machine stop", func(t *testing.T) {
		_, err := r.c.CreateContainer(r.ctx(), r.containerRequest(id, "tail", "tail"))
		require.NoError(t, err)
		_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "tail"})
		require.NoError(t, err)
		r.awaitContainer(id, "tail", v1alpha2.ContainerState_CONTAINER_STATE_RUNNING)
		require.NoError(t, r.containerWrite(id, "tail", "/tmp/kept", []byte("kept")))
		setup := r.containerRequest(id, "setup", "setup")
		setup.Command = r.program("exit", "0")
		_, err = r.c.CreateContainer(r.ctx(), setup)
		require.NoError(t, err)
		_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "setup"})
		require.NoError(t, err)
		r.awaitContainer(id, "setup", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
		r.stop(id)
		done := r.awaitContainer(id, "tail", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
		assert.EqualValues(t, 255, done.GetExit().GetExitCode(), "a container in a VM that ended under it is 255")
		assert.NotEmpty(t, done.GetExit().GetReason(), "and says why, which a process that ended with 255 does not")
		if r.info().GetRelease() >= 14 {
			t.Run("restart", func(t *testing.T) {
				r.start(id)
				_, err := r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "tail"})
				require.NoError(t, err, "start a container a VM ended under, on the Machine that is Running again")
				back := r.awaitContainer(id, "tail", v1alpha2.ContainerState_CONTAINER_STATE_RUNNING)
				assert.Nil(t, back.GetExit(), "the earlier end is cleared")
				assert.Nil(t, back.GetEndedAt())
				got, err := r.containerRead(id, "tail", "/tmp/kept")
				require.NoError(t, err, "read what the container wrote before the restart")
				assert.Equal(t, "kept", string(got), "its writable layer was kept")
				_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "setup"})
				r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start a container that exited of itself before the restart")
				_, err = r.c.StopContainer(r.ctx(), &v1alpha2.StopContainerRequest{MachineId: id, Name: "tail"})
				require.NoError(t, err)
				r.awaitContainer(id, "tail", v1alpha2.ContainerState_CONTAINER_STATE_EXITED)
				_, err = r.c.StartContainer(r.ctx(), &v1alpha2.StartContainerRequest{MachineId: id, Name: "tail"})
				r.kind(err, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, "start a container that ended in a VM that kept running")
			})
		}
		_, err = r.c.DeleteContainer(r.ctx(), &v1alpha2.DeleteContainerRequest{MachineId: id, Name: "tail"})
		require.NoError(t, err, "delete a container of a Stopped Machine")
	})
}

// podRequest is a Create Machine request of the Pod form.
func (r *run) podRequest(id string, volumes []*v1alpha2.Volume) *v1alpha2.CreateMachineRequest {
	q := r.request(id)
	q.ImageDigest = ""
	q.Pod = &v1alpha2.PodForm{Volumes: volumes}
	return q
}

// containerRequest is a Create container request for the configured image, running the program
// that waits.
func (r *run) containerRequest(id, name, kubernetesName string) *v1alpha2.CreateContainerRequest {
	return &v1alpha2.CreateContainerRequest{
		MachineId: id, RequestId: "req-" + name, Name: name, KubernetesName: kubernetesName,
		ImageDigest: r.cfg.ImageDigest, Command: r.program("wait"),
	}
}

// awaitContainer waits for the container to be in the state and returns its report.
func (r *run) awaitContainer(id, name string, want v1alpha2.ContainerState) *v1alpha2.Container {
	r.t.Helper()
	deadline := time.Now().Add(r.timeout())
	for {
		for _, c := range r.inspect(id).GetContainers() {
			if c.GetName() == name && c.GetState() == want {
				return c
			}
		}
		require.True(r.t, time.Now().Before(deadline), "container %s of %s reaches %s", name, id, want)
		time.Sleep(50 * time.Millisecond)
	}
}

// containerExec runs a command in a container's root, "" the guest's own, and returns its output
// once it ends with exit code 0, or an empty output for one that exits 1.
func (r *run) containerExec(id, container, exec string, command []string) string {
	r.t.Helper()
	_, err := r.c.Exec(r.ctx(), &v1alpha2.ExecRequest{MachineId: id, Container: container, ExecId: exec, RequestId: "req-" + exec, Command: command})
	require.NoError(r.t, err, "exec %s in %q", exec, container)
	var out []byte
	deadline := time.Now().Add(r.timeout())
	for {
		stream, err := r.c.ReadExecOutput(r.ctx(), &v1alpha2.ReadExecOutputRequest{MachineId: id, Container: container, ExecId: exec, AfterOffset: uint64(len(out))})
		require.NoError(r.t, err)
		for {
			msg, err := stream.Recv()
			if errors.Is(err, io.EOF) {
				break
			}
			require.NoError(r.t, err, "read the output of %s", exec)
			out = append(out, msg.GetChunk().GetData()...)
			if rec := msg.GetRecord(); rec != nil {
				assert.Contains(r.t, []int32{0, 1}, rec.GetExitCode(), "the command exits 0, or 1 for a variable not set")
				return string(out)
			}
		}
		require.True(r.t, time.Now().Before(deadline), "the command %s ends", exec)
		time.Sleep(50 * time.Millisecond)
	}
}

// containerEntrypoint reads the output and the end of a container's process, the exec "entrypoint".
func (r *run) containerEntrypoint(id, container string) (string, *v1alpha2.ExecRecord) {
	r.t.Helper()
	stream, err := r.c.ReadExecOutput(r.ctx(), &v1alpha2.ReadExecOutputRequest{MachineId: id, Container: container, ExecId: "entrypoint"})
	require.NoError(r.t, err)
	var out []byte
	for {
		msg, err := stream.Recv()
		require.NoError(r.t, err, "read the output of the entrypoint of %s", container)
		out = append(out, msg.GetChunk().GetData()...)
		if rec := msg.GetRecord(); rec != nil {
			return string(out), rec
		}
	}
}

func (r *run) containerWrite(id, container, path string, content []byte) error {
	stream, err := r.c.WriteFile(r.ctx())
	if err != nil {
		return err
	}
	if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: id, Container: container, Path: path}}}); err != nil {
		return err
	}
	if err := stream.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: content}}); err != nil {
		return err
	}
	_, err = stream.CloseAndRecv()
	return err
}

func (r *run) containerRead(id, container, path string) ([]byte, error) {
	stream, err := r.c.ReadFile(r.ctx(), &v1alpha2.ReadFileRequest{MachineId: id, Container: container, Path: path})
	if err != nil {
		return nil, err
	}
	var out []byte
	for {
		msg, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, msg.GetChunk()...)
	}
}
