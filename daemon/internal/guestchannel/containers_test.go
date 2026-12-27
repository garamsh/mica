package guestchannel_test

import (
	"context"
	"time"

	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/garamsh/mica/daemon/internal/guestapi/v1alpha1"
	"github.com/garamsh/mica/daemon/internal/guestchannel"
	"github.com/garamsh/mica/daemon/internal/machine"
)

func (a *agent) container(call, name string, state guestv1alpha1.ContainerState) (*guestv1alpha1.Container, error) {
	a.mu.Lock()
	a.containerCalls = append(a.containerCalls, call+" "+name)
	a.mu.Unlock()
	if err := a.failure(call); err != nil {
		return nil, err
	}
	return &guestv1alpha1.Container{Name: name, State: state}, nil
}

func (a *agent) CreateContainer(_ context.Context, r *guestv1alpha1.CreateContainerRequest) (*guestv1alpha1.CreateContainerResponse, error) {
	a.mu.Lock()
	a.created = r
	a.mu.Unlock()
	c, err := a.container("CreateContainer", r.GetName(), guestv1alpha1.ContainerState_CONTAINER_STATE_CREATED)
	return &guestv1alpha1.CreateContainerResponse{Container: c}, err
}

func (a *agent) StartContainer(_ context.Context, r *guestv1alpha1.StartContainerRequest) (*guestv1alpha1.StartContainerResponse, error) {
	c, err := a.container("StartContainer", r.GetName(), guestv1alpha1.ContainerState_CONTAINER_STATE_RUNNING)
	if c != nil {
		c.Process = &guestv1alpha1.ExecRecord{ExecId: "entrypoint", Status: guestv1alpha1.ExecStatus_EXEC_STATUS_STARTED}
	}
	return &guestv1alpha1.StartContainerResponse{Container: c}, err
}

func (a *agent) StopContainer(_ context.Context, r *guestv1alpha1.StopContainerRequest) (*guestv1alpha1.StopContainerResponse, error) {
	a.mu.Lock()
	a.containerCalls = append(a.containerCalls, "StopContainer "+r.GetName()+" "+r.GetGrace().AsDuration().String())
	a.mu.Unlock()
	if err := a.failure("StopContainer"); err != nil {
		return nil, err
	}
	return &guestv1alpha1.StopContainerResponse{Container: &guestv1alpha1.Container{
		Name: r.GetName(), State: guestv1alpha1.ContainerState_CONTAINER_STATE_EXITED,
		Process: &guestv1alpha1.ExecRecord{ExecId: "entrypoint", Status: guestv1alpha1.ExecStatus_EXEC_STATUS_EXITED, TermSignal: r.GetSignal()},
	}}, nil
}

func (a *agent) DeleteContainer(_ context.Context, r *guestv1alpha1.DeleteContainerRequest) (*guestv1alpha1.DeleteContainerResponse, error) {
	_, err := a.container("DeleteContainer", r.GetName(), 0)
	return &guestv1alpha1.DeleteContainerResponse{}, err
}

func (a *agent) claims(call string) error {
	a.mu.Lock()
	a.claimCalls = append(a.claimCalls, call)
	a.mu.Unlock()
	return a.failure(call)
}

func (a *agent) SyncClaims(context.Context, *guestv1alpha1.SyncClaimsRequest) (*guestv1alpha1.SyncClaimsResponse, error) {
	return &guestv1alpha1.SyncClaimsResponse{}, a.claims("SyncClaims")
}

func (a *agent) FreezeClaims(context.Context, *guestv1alpha1.FreezeClaimsRequest) (*guestv1alpha1.FreezeClaimsResponse, error) {
	return &guestv1alpha1.FreezeClaimsResponse{}, a.claims("FreezeClaims")
}

func (a *agent) ThawClaims(context.Context, *guestv1alpha1.ThawClaimsRequest) (*guestv1alpha1.ThawClaimsResponse, error) {
	return &guestv1alpha1.ThawClaimsResponse{}, a.claims("ThawClaims")
}

func TestBoot_APodFormBootSendsTheVolumesAndNoImage(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.features = []string{"containers/v1", "claims/v1"}

	_, err := h.guest.Boot(context.Background(), "m", machine.GuestBoot{Pod: &machine.GuestPod{ShareProcessNamespace: true, Volumes: []machine.GuestVolume{
		{Name: "d", Medium: machine.VolumeDisk},
		{Name: "m", Medium: machine.VolumeMemory, SizeBytes: 1 << 20},
		{Name: "i", Medium: machine.VolumeImage, ImageUUID: "u"},
		{Name: "c", Medium: machine.VolumeClaim, SizeBytes: 1 << 30, DiskUUID: "d", FSGroup: 2000},
	}}})
	require.NoError(t, err)
	assert.Empty(t, a.boot.GetImageUuid())
	assert.Nil(t, a.boot.GetRun(), "a Pod-form guest runs nothing of its own")
	assert.True(t, a.boot.GetPod().GetShareProcessNamespace())
	vs := a.boot.GetPod().GetVolumes()
	require.Len(t, vs, 4)
	assert.Equal(t, guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_DISK, vs[0].GetMedium())
	assert.EqualValues(t, 1<<20, vs[1].GetSizeBytes())
	assert.Equal(t, "u", vs[2].GetImageUuid())
	assert.Equal(t, guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_IMAGE, vs[2].GetMedium())
	assert.Equal(t, guestv1alpha1.VolumeMedium_VOLUME_MEDIUM_CLAIM, vs[3].GetMedium())
	assert.Equal(t, "d", vs[3].GetDiskUuid())
	assert.EqualValues(t, 2000, vs[3].GetFsGroup())
}

func TestBoot_AClaimIsRefusedBeforeItIsSentToAnAgentWithoutClaims(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.features = []string{"containers/v1"}

	_, err := h.guest.Boot(context.Background(), "m", machine.GuestBoot{Pod: &machine.GuestPod{Volumes: []machine.GuestVolume{{Name: "c", Medium: machine.VolumeClaim, DiskUUID: "d"}}}})
	require.ErrorIs(t, err, machine.ErrClaimsUnsupported)
	assert.Nil(t, a.boot, "nothing of the boot reached the agent")
}

// Each call reaches the agent as itself, and its failure comes back.
func TestClaimCalls_AreSentAndTheirFailuresAnswered(t *testing.T) {
	for name, call := range map[string]func(*guestchannel.Guest, context.Context, machine.MachineID) error{
		"SyncClaims":   (*guestchannel.Guest).SyncClaims,
		"FreezeClaims": (*guestchannel.Guest).FreezeClaims,
		"ThawClaims":   (*guestchannel.Guest).ThawClaims,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			require.NoError(t, call(h.guest, context.Background(), "m"))
			assert.Equal(t, []string{name}, a.claimCalls)
			a.fail = map[string]error{name: status.Error(codes.Internal, "input/output error")}
			require.ErrorContains(t, call(h.guest, context.Background(), "m"), "input/output error")
		})
	}
}

func TestBoot_APodFormBootIsRefusedBeforeItIsSentToAnAgentWithoutContainers(t *testing.T) {
	h := newHarness(t)
	a := h.agentOf(t, "m")
	a.features = []string{"terminal/v1"}

	_, err := h.guest.Boot(context.Background(), "m", machine.GuestBoot{Pod: &machine.GuestPod{}})
	require.ErrorIs(t, err, machine.ErrPodUnsupported)
	assert.Nil(t, a.boot, "nothing of the boot reached the agent")
}

func TestContainerCalls_AreSentAndTheirAnswersMapped(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	a := h.agentOf(t, "m")

	status1, err := h.guest.CreateContainer(ctx, "m", machine.GuestContainer{
		ContainerSpec: machine.ContainerSpec{Name: "web", Image: "sha256:abc", NoNewPrivileges: true, ReadOnlyRoot: true, Capabilities: []string{"CHOWN"},
			Mounts: []machine.ContainerMount{{Volume: "v", Path: "/data", SubPath: "s", ReadOnly: true}}},
		ImageUUID: "uuid", Run: machine.ExecSpec{Command: []string{"serve"}, AdditionalGIDs: []uint32{0, 2000}, Env: map[string]string{"A": "b"}},
	})
	require.NoError(t, err)
	assert.Equal(t, machine.ContainerCreated, status1.State)
	assert.Nil(t, status1.Process)
	assert.Equal(t, "uuid", a.created.GetImageUuid())
	assert.Equal(t, []uint32{0, 2000}, a.created.GetAdditionalGids())
	assert.Equal(t, "sha256:abc", a.created.GetImageDigest())
	assert.Equal(t, []string{"serve"}, a.created.GetCommand())
	assert.True(t, a.created.GetNoNewPrivileges())
	assert.True(t, a.created.GetReadOnlyRoot())
	assert.Equal(t, []string{"CHOWN"}, a.created.GetCapabilities().GetNames())
	require.Len(t, a.created.GetMounts(), 1)
	assert.Equal(t, "s", a.created.GetMounts()[0].GetSubPath())

	started, err := h.guest.StartContainer(ctx, "m", "web")
	require.NoError(t, err)
	assert.Equal(t, machine.ContainerRunning, started.State)
	require.NotNil(t, started.Process)
	assert.Equal(t, machine.ExecStarted, started.Process.Status)

	stopped, err := h.guest.StopContainer(ctx, "m", "web", 15, 3*time.Second)
	require.NoError(t, err)
	assert.Equal(t, machine.ContainerExited, stopped.State)
	assert.EqualValues(t, 15, stopped.Process.TermSignal)

	require.NoError(t, h.guest.DeleteContainer(ctx, "m", "web"))
	assert.Equal(t, []string{"CreateContainer web", "StartContainer web", "StopContainer web 3s", "DeleteContainer web"}, a.containerCalls)

	a.fail = map[string]error{"DeleteContainer": status.Error(codes.NotFound, "no such container")}
	require.ErrorIs(t, h.guest.DeleteContainer(ctx, "m", "gone"), machine.ErrContainerAbsent)
}

func TestGuestCalls_NameTheContainerOfTheirContext(t *testing.T) {
	ctx := machine.WithContainer(context.Background(), "web")
	h := newHarness(t)
	a := h.agentOf(t, "m")

	_, err := h.guest.Exec(ctx, "m", "e", machine.ExecSpec{Command: []string{"sh"}})
	require.NoError(t, err)
	assert.Equal(t, "web", a.exec.GetContainer())

	_, err = h.guest.Exec(context.Background(), "m", "e2", machine.ExecSpec{Command: []string{"sh"}})
	require.NoError(t, err)
	assert.Empty(t, a.exec.GetContainer(), "the guest's own root is named by no container")
}

func TestCreateContainer_SendsCapabilitiesAsGivenAndNoneAsUnset(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		spec    machine.ContainerSpec
		present bool
		names   []string
	}{
		"not set":         {spec: machine.ContainerSpec{Name: "a", Image: "sha256:abc"}},
		"set and none":    {spec: machine.ContainerSpec{Name: "a", Image: "sha256:abc", CapabilitiesSet: true}, present: true},
		"set with a name": {spec: machine.ContainerSpec{Name: "a", Image: "sha256:abc", CapabilitiesSet: true, Capabilities: []string{"KILL"}}, present: true, names: []string{"KILL"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			a := h.agentOf(t, "m")
			_, err := h.guest.CreateContainer(ctx, "m", machine.GuestContainer{ContainerSpec: tc.spec, ImageUUID: "u"})
			require.NoError(t, err)
			assert.Equal(t, tc.present, a.created.GetCapabilities() != nil, "an empty set is present, not absent")
			assert.Equal(t, tc.names, a.created.GetCapabilities().GetNames())
		})
	}
}
