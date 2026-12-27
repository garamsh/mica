package api

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/garamsh/mica/daemon/internal/machine"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

func TestPodOf_ConvertsTheVolumesAndLeavesTheMediumOutAsTheDisk(t *testing.T) {
	assert.Nil(t, podOf(nil), "no Pod form is the image form")

	pod := podOf(&v1alpha2.PodForm{Volumes: []*v1alpha2.Volume{
		{Name: "a"},
		{Name: "b", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY, SizeBytes: 16 << 20},
		{Name: "c", Medium: v1alpha2.VolumeMedium_VOLUME_MEDIUM_IMAGE, ImageDigest: "sha256:abc"},
		{Name: "d", Medium: 99},
	}})
	require.Len(t, pod.Volumes, 4)
	assert.Equal(t, machine.VolumeDisk, pod.Volumes[0].Medium, "a medium left out is the root disk's")
	assert.Equal(t, machine.Volume{Name: "b", Medium: machine.VolumeMemory, SizeBytes: 16 << 20}, pod.Volumes[1])
	assert.Equal(t, machine.Volume{Name: "c", Medium: machine.VolumeImage, Image: "sha256:abc"}, pod.Volumes[2])
	assert.Zero(t, pod.Volumes[3].Medium, "a medium the node does not know stays none, for the lifecycle to refuse")

	back := podToWire(pod)
	assert.Equal(t, "sha256:abc", back.GetVolumes()[2].GetImageDigest())
	assert.Equal(t, v1alpha2.VolumeMedium_VOLUME_MEDIUM_MEMORY, back.GetVolumes()[1].GetMedium())
}

func TestContainerSpecOf_CarriesEveryFieldOfTheRequest(t *testing.T) {
	spec := containerSpecOf(&v1alpha2.CreateContainerRequest{
		Name: "web", KubernetesName: "k-web", ImageDigest: "sha256:abc",
		Command: []string{"serve"}, Args: []string{"--x"}, Env: []*v1alpha2.EnvVar{{Name: "A", Value: "b"}},
		User: "1000", AdditionalGids: []uint32{0, 2000}, WorkingDir: "/srv", Capabilities: []string{"NET_BIND_SERVICE"},
		CpuLimitMillis: 500, MemoryLimitBytes: 1 << 20, WritableLayerBytes: 2 << 20,
		Terminal: &v1alpha2.TerminalSize{Rows: 24, Columns: 80}, Stdin: true,
		Mounts:          []*v1alpha2.ContainerMount{{Volume: "v", Path: "/data", SubPath: "web", ReadOnly: true}},
		NoNewPrivileges: true, ReadOnlyRoot: true,
	})
	assert.Equal(t, machine.ContainerSpec{
		Name: "web", KubernetesName: "k-web", Image: "sha256:abc",
		Command: []string{"serve"}, Args: []string{"--x"}, Env: []machine.EnvVar{{Name: "A", Value: "b"}},
		User: "1000", AdditionalGIDs: []uint32{0, 2000}, WorkingDir: "/srv", Capabilities: []string{"NET_BIND_SERVICE"}, CapabilitiesSet: true,
		CPUMillis: 500, MemoryBytes: 1 << 20, WritableLayerBytes: 2 << 20,
		Terminal: &machine.TerminalSize{Rows: 24, Columns: 80}, Stdin: true,
		Mounts:          []machine.ContainerMount{{Volume: "v", Path: "/data", SubPath: "web", ReadOnly: true}},
		NoNewPrivileges: true, ReadOnlyRoot: true,
	}, spec)
}

func TestContainerToWire_ReportsStateExitAndTimes(t *testing.T) {
	started := time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC)
	wire := containerToWire(machine.Container{
		ContainerSpec: machine.ContainerSpec{Name: "web", KubernetesName: "k-web", Image: "sha256:abc"},
		State:         machine.ContainerExited,
		Exit:          &machine.ExecRecord{ID: "entrypoint", Status: machine.ExecExited, ExitCode: 3},
		StartedAt:     started,
	})
	assert.Equal(t, "web", wire.GetName())
	assert.Equal(t, "k-web", wire.GetKubernetesName())
	assert.Equal(t, "sha256:abc", wire.GetImageDigest())
	assert.Equal(t, v1alpha2.ContainerState_CONTAINER_STATE_EXITED, wire.GetState())
	assert.EqualValues(t, 3, wire.GetExit().GetExitCode())
	assert.Equal(t, timestamppb.New(started), wire.GetStartedAt())
	assert.Nil(t, wire.GetEndedAt(), "a time never set is not reported")

	created := containerToWire(machine.Container{ContainerSpec: machine.ContainerSpec{Name: "x"}, State: machine.ContainerCreated})
	assert.Nil(t, created.GetExit())
	assert.Nil(t, created.GetStartedAt())
}

func TestContainerSpecOf_TellsNoCapabilitiesFromTheDefault(t *testing.T) {
	unset := containerSpecOf(&v1alpha2.CreateContainerRequest{Name: "a"})
	assert.False(t, unset.CapabilitiesSet, "no capabilities and not set leaves the guest's default")
	none := containerSpecOf(&v1alpha2.CreateContainerRequest{Name: "a", CapabilitiesSet: true})
	assert.True(t, none.CapabilitiesSet, "set with no names keeps none")
	assert.Empty(t, none.Capabilities)
}

func TestPodOf_CarriesShareProcessNamespaceBothWays(t *testing.T) {
	pod := podOf(&v1alpha2.PodForm{ShareProcessNamespace: true})
	assert.True(t, pod.ShareProcessNamespace)
	assert.True(t, podToWire(pod).GetShareProcessNamespace())
	assert.False(t, podOf(&v1alpha2.PodForm{}).ShareProcessNamespace)
}
