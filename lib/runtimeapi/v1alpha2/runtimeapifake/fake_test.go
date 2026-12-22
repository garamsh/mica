package runtimeapifake_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapifake"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2/runtimeapitest"
)

const (
	image    = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	pullable = "sha256:fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	docker   = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	schema1  = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

// The layers the fake's layer directory holds in the conformance runs that give it one.
var layers = []*v1alpha2.Layer{
	{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SizeBytes: 4 << 20, FilesystemUuid: "0b8f6a4e-3c1d-4f2a-9e7b-5d6c8a1f2e3d"},
	{Digest: "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", SizeBytes: 1 << 20, FilesystemUuid: "7c2e9d1a-5b4f-4e8c-a3d6-2f1b0e9c8d7a"},
}

// corruptLayer names a file of the fake's layer directory that does not hash to it.
const corruptLayer = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// withLayers is the option giving the fake the layer directory that holds layers.
func withLayers() []runtimeapifake.Option {
	var options []runtimeapifake.Option
	for _, l := range layers {
		options = append(options, runtimeapifake.WithLayer(l.GetDigest(), l.GetSizeBytes(), l.GetFilesystemUuid()))
	}
	return append(options, runtimeapifake.WithCorruptLayer(corruptLayer))
}

// The fake passes the conformance test with the snapshot, hotplug and host directory capabilities,
// and with none, where the scenarios check that the calls those capabilities gate are refused; with
// a Machine prefix, where CreateFields asks for an address inside it, and without one; and
// with a layer directory and without one, where Layers checks that a layer is refused.
func TestConformance(t *testing.T) {
	for name, tc := range map[string]struct {
		options []runtimeapifake.Option
		layers  []*v1alpha2.Layer
	}{
		"default": {append(withLayers(), runtimeapifake.WithHostDirectoryRoot("/srv/share", 1000, 1000),
			runtimeapifake.WithMachinePrefix(netip.MustParsePrefix("10.77.0.0/24"))), layers},
		"no capabilities": {append(withLayers(), runtimeapifake.WithCapabilities()), layers},
		// A log shorter than the scenarios' events, so streams resume past dropped ones.
		"a short event retention": {[]runtimeapifake.Option{runtimeapifake.WithEventRetention(16)}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			fake := runtimeapifake.New(append(tc.options, runtimeapifake.WithPullable(pullable, 32<<20),
				runtimeapifake.WithPullableManifest(docker, 16<<20, runtimeapifake.MediaTypeDockerManifest),
				runtimeapifake.WithPullableManifest(schema1, 16<<20, runtimeapifake.MediaTypeDockerSchema1))...)
			fake.ProvideConfigured(image, 64<<20, runtimeapifake.ImageConfig{Env: map[string]string{"IMAGE": "conformance"}, WorkingDir: "/srv"})
			runtimeapitest.Run(t, runtimeapitest.Config{
				Conn: fake.Dial(t), ImageDigest: image, ImageEnv: map[string]string{"IMAGE": "conformance"},
				PullImage:        &v1alpha2.ImageRef{Repository: "registry.example/conformance", Digest: pullable},
				PullDockerImage:  &v1alpha2.ImageRef{Repository: "registry.example/conformance-docker", Digest: docker},
				PullSchema1Image: &v1alpha2.ImageRef{Repository: "registry.example/conformance-schema1", Digest: schema1},
				HostDirectory:    "/srv/share/conformance",
				BootSet:          &runtimeapitest.BootSetFiles{Kernel: []byte("a kernel"), Initrd: []byte("an initrd")},
				ConsoleEchoes:    true,
				Pods:             true,
				ClaimDirectory:   "/claims/data",
				Layers:           tc.layers,
				CorruptLayer:     corrupt(tc.layers),
			})
		})
	}
}

// A capability set is reported as given.
func TestWithCapabilities_IsReported(t *testing.T) {
	fake := runtimeapifake.New(runtimeapifake.WithCapabilities(v1alpha2.Capability_CAPABILITY_CONSOLE))
	info, err := fake.GetRuntimeInfo(t.Context(), &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	require.Len(t, info.GetDrivers(), 1)
	assert.Equal(t, []v1alpha2.Capability{v1alpha2.Capability_CAPABILITY_CONSOLE}, info.GetDrivers()[0].GetCapabilities())
}

// A node of a Machine prefix reports it, numbers its Machines inside it, gives one the address it
// asks for and refuses the prefix's network and broadcast addresses, an IPv6 address and a routed
// prefix overlapping the Machine prefix.
func TestWithMachinePrefix_NumbersTheMachinesInsideIt(t *testing.T) {
	fake := runtimeapifake.New(runtimeapifake.WithMachinePrefix(netip.MustParsePrefix("10.77.0.0/24")))
	fake.Provide(image, 64<<20)
	ctx := t.Context()
	info, err := fake.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.77.0.0/24"}, info.GetMachinePrefixes())
	create := func(id string, change func(*v1alpha2.CreateMachineRequest)) (*v1alpha2.Machine, error) {
		req := &v1alpha2.CreateMachineRequest{MachineId: id, RequestId: "q-" + id, ImageDigest: image, Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28}
		if change != nil {
			change(req)
		}
		resp, err := fake.CreateMachine(ctx, req)
		return resp.GetMachine(), err
	}

	asked, err := create("asked", func(q *v1alpha2.CreateMachineRequest) {
		q.RequestedIpv4 = "10.77.0.1"
		q.RoutedPrefixes = []string{"198.51.100.0/24"}
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"10.77.0.1"}, asked.GetAddresses())
	assert.Equal(t, []string{"198.51.100.0/24"}, asked.GetRoutedPrefixes())
	numbered, err := create("numbered", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"10.77.0.2"}, numbered.GetAddresses(), "the lowest address no Machine holds")

	for name, change := range map[string]func(*v1alpha2.CreateMachineRequest){
		"the network address":   func(q *v1alpha2.CreateMachineRequest) { q.RequestedIpv4 = "10.77.0.0" },
		"the broadcast address": func(q *v1alpha2.CreateMachineRequest) { q.RequestedIpv4 = "10.77.0.255" },
		"an IPv6 address":       func(q *v1alpha2.CreateMachineRequest) { q.RequestedIpv6 = "fd77::5" },
	} {
		_, err := create("refused", change)
		assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_REJECTED, v1alpha2.KindOf(err), name)
	}
	_, err = create("refused", func(q *v1alpha2.CreateMachineRequest) { q.RequestedIpv4 = "10.77.0.1" })
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, v1alpha2.KindOf(err), "an address another Machine holds")
	_, err = create("refused", func(q *v1alpha2.CreateMachineRequest) { q.RoutedPrefixes = []string{"10.77.0.0/25"} })
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, v1alpha2.KindOf(err), "a routed prefix inside the Machine prefix")
}

// An entrypoint the test ends stops its Machine with the reason a node gives and the record, and a
// start clears the record.
func TestEndEntrypoint_StopsTheMachineWithItsRecord(t *testing.T) {
	fake := runtimeapifake.New()
	fake.Provide(image, 64<<20)
	ctx := t.Context()
	_, err := fake.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Minute), RenewalNumber: 1})
	require.NoError(t, err)
	_, err = fake.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: "m1", RequestId: "q1", ImageDigest: image, Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28})
	require.NoError(t, err)
	assert.False(t, fake.EndEntrypoint("m1", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED}), "a Created Machine runs no entrypoint")
	_, err = fake.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m1"})
	require.NoError(t, err)

	require.True(t, fake.EndEntrypoint("m1", &v1alpha2.ExecRecord{Status: v1alpha2.ExecStatus_EXEC_STATUS_EXITED, ExitCode: 3}))
	m, err := fake.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	assert.Equal(t, v1alpha2.MachineState_MACHINE_STATE_STOPPED, m.GetMachine().GetState())
	assert.Equal(t, "the VMM ended with no call asking it to: the entrypoint exited with code 3", m.GetMachine().GetLastFailureReason())
	assert.Equal(t, int32(3), m.GetMachine().GetEntrypointEnd().GetExitCode())
	assert.Equal(t, "entrypoint", m.GetMachine().GetEntrypointEnd().GetExecId())

	_, err = fake.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	m, err = fake.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	assert.Nil(t, m.GetMachine().GetEntrypointEnd(), "a start clears the entrypoint's end")
}

// A patch at its base digest applies its unified diff, and one whose diff leaves the file
// elsewhere than the expected digest changes nothing.
func TestPatchFile_AppliesAUnifiedDiff(t *testing.T) {
	fake := runtimeapifake.New()
	fake.Provide(image, 64<<20)
	conn := v1alpha2.NewRuntimeServiceClient(fake.Dial(t))
	ctx := t.Context()
	_, err := conn.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Minute), RenewalNumber: 1})
	require.NoError(t, err)
	_, err = conn.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{MachineId: "m1", RequestId: "q1", ImageDigest: image, Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 1 << 28}, RootDiskBytes: 1 << 28})
	require.NoError(t, err)
	_, err = conn.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: "m1"})
	require.NoError(t, err)
	write, err := conn.WriteFile(ctx)
	require.NoError(t, err)
	require.NoError(t, write.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Start{Start: &v1alpha2.WriteFileStart{MachineId: "m1", Path: "/etc/conf"}}}))
	require.NoError(t, write.Send(&v1alpha2.WriteFileRequest{Part: &v1alpha2.WriteFileRequest_Chunk{Chunk: []byte("a\nb\nc\n")}}))
	_, err = write.CloseAndRecv()
	require.NoError(t, err)

	digest := func(s string) string { sum := sha256.Sum256([]byte(s)); return "sha256:" + hex.EncodeToString(sum[:]) }
	diff := "--- a/conf\n+++ b/conf\n@@ -1,3 +1,3 @@\n a\n-b\n+B\n c\n"
	_, err = conn.PatchFile(ctx, &v1alpha2.PatchFileRequest{MachineId: "m1", Path: "/etc/conf", BaseDigest: digest("a\nb\nc\n"), ExpectedDigest: digest("a\nX\nc\n"), Patch: []byte(diff)})
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err), "a diff that does not reach the expected digest")
	_, err = conn.PatchFile(ctx, &v1alpha2.PatchFileRequest{MachineId: "m1", Path: "/etc/conf", BaseDigest: digest("a\nb\nc\n"), ExpectedDigest: digest("a\nB\nc\n"), Patch: []byte(diff)})
	require.NoError(t, err)
	read, err := conn.ReadFile(ctx, &v1alpha2.ReadFileRequest{MachineId: "m1", Path: "/etc/conf"})
	require.NoError(t, err)
	got, err := read.Recv()
	require.NoError(t, err)
	assert.Equal(t, "a\nB\nc\n", string(got.GetChunk()))
}

// The fake holds the latest events its retention says, reports it, and answers a stream resumed
// after a dropped one with "resync required".
func TestWithEventRetention_DropsTheOldestAndResyncsAStreamBehindIt(t *testing.T) {
	fake := runtimeapifake.New(runtimeapifake.WithEventRetention(2))
	ctx := t.Context()
	info, err := fake.GetRuntimeInfo(ctx, &v1alpha2.GetRuntimeInfoRequest{})
	require.NoError(t, err)
	assert.Equal(t, uint32(2), info.GetEventRetention())
	for n := uint64(1); n <= 4; n++ {
		_, err := fake.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Minute), RenewalNumber: n})
		require.NoError(t, err, "each renewal is an event")
	}
	c := v1alpha2.NewRuntimeServiceClient(fake.Dial(t))

	oldest, err := c.WatchEvents(ctx, &v1alpha2.WatchEventsRequest{})
	require.NoError(t, err)
	ev, err := oldest.Recv()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), ev.GetSequence(), "zero starts at the oldest held, the third")

	behind, err := c.WatchEvents(ctx, &v1alpha2.WatchEventsRequest{AfterSequence: 1})
	require.NoError(t, err)
	ev, err = behind.Recv()
	require.NoError(t, err)
	assert.NotNil(t, ev.GetResyncRequired(), "the second is no longer held: %v", ev)

	held, err := c.WatchEvents(ctx, &v1alpha2.WatchEventsRequest{AfterSequence: 2})
	require.NoError(t, err)
	ev, err = held.Recv()
	require.NoError(t, err)
	assert.Equal(t, uint64(3), ev.GetSequence(), "after the second comes the third, which is held")
}

// corrupt is the corrupt layer of a run whose fake has a layer directory, and none otherwise.
func corrupt(layers []*v1alpha2.Layer) string {
	if len(layers) == 0 {
		return ""
	}
	return corruptLayer
}
