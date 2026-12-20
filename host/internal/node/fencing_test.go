package node

import (
	"context"
	"io"
	"log/slog"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2"
	"github.com/garamsh/mvmd/lib/runtimeapi/v1alpha2/runtimeapifake"
)

// fencedImage is the digest of the image the fencing tests' Machines run.
const fencedImage = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// downableRuntime is the fake node of the runtime API, which refuses a start
// while its deadline is not armed and stops every Machine when it passes, as
// mvmd does, and whose deadline calls fail as unavailable while down is set.
type downableRuntime struct {
	*runtimeapifake.Server
	down atomic.Bool
}

func (d *downableRuntime) RenewDeadline(ctx context.Context, req *v1alpha2.RenewDeadlineRequest) (*v1alpha2.RenewDeadlineResponse, error) {
	if d.down.Load() {
		return nil, status.Error(codes.Unavailable, "down")
	}
	return d.Server.RenewDeadline(ctx, req)
}

func (d *downableRuntime) InspectDeadline(ctx context.Context, req *v1alpha2.InspectDeadlineRequest) (*v1alpha2.InspectDeadlineResponse, error) {
	if d.down.Load() {
		return nil, status.Error(codes.Unavailable, "down")
	}
	return d.Server.InspectDeadline(ctx, req)
}

// serveFencedRuntime serves a fake node that holds fencedImage and answers a
// client of it.
func serveFencedRuntime(t *testing.T) (*downableRuntime, v1alpha2.RuntimeServiceClient) {
	t.Helper()
	fake := &downableRuntime{Server: runtimeapifake.New()}
	t.Cleanup(fake.Stop)
	fake.Provide(fencedImage, 1<<20)
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	v1alpha2.RegisterRuntimeServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///fake", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return fake, v1alpha2.NewRuntimeServiceClient(conn)
}

func createFenced(t *testing.T, ctx context.Context, client v1alpha2.RuntimeServiceClient, id string) {
	t.Helper()
	_, err := client.CreateMachine(ctx, &v1alpha2.CreateMachineRequest{
		MachineId: id, RequestId: "create-" + id, ImageDigest: fencedImage,
		Resources: &v1alpha2.Resources{CpuCount: 1, MemoryBytes: 256 << 20}, RootDiskBytes: 1 << 30,
	})
	require.NoError(t, err)
}

func startFenced(ctx context.Context, client v1alpha2.RuntimeServiceClient, id string) error {
	_, err := client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: id})
	return err
}

func machineState(t *testing.T, ctx context.Context, client v1alpha2.RuntimeServiceClient, id string) v1alpha2.MachineState {
	t.Helper()
	got, err := client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
	require.NoError(t, err)
	return got.GetMachine().GetState()
}

func deadlineOf(t *testing.T, ctx context.Context, client v1alpha2.RuntimeServiceClient) *v1alpha2.DeadlineStatus {
	t.Helper()
	got, err := client.InspectDeadline(ctx, &v1alpha2.InspectDeadlineRequest{})
	require.NoError(t, err)
	return got.GetStatus()
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// Arm arms the deadline of every handler, so a start the handler's mvmd
// refused before it is permitted after it.
func TestFencer_ArmArmsEachHandlersDeadlineSoAStartIsPermitted(t *testing.T) {
	ctx := context.Background()
	_, light := serveFencedRuntime(t)
	_, computer := serveFencedRuntime(t)
	fencer, err := NewFencer(Runtimes{"mvmd-light": light, "mvmd-computer": computer}, time.Hour, quietLog())
	require.NoError(t, err)

	for name, client := range map[string]v1alpha2.RuntimeServiceClient{"mvmd-light": light, "mvmd-computer": computer} {
		createFenced(t, ctx, client, "m")
		err := startFenced(ctx, client, "m")
		require.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_PRECONDITION_FAILED, v1alpha2.KindOf(err), "%s refuses a start before the deadline is armed: %v", name, err)
	}

	require.NoError(t, fencer.Arm(ctx))

	for name, client := range map[string]v1alpha2.RuntimeServiceClient{"mvmd-light": light, "mvmd-computer": computer} {
		st := deadlineOf(t, ctx, client)
		assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED, st.GetPhase(), name)
		assert.Equal(t, time.Hour, st.GetLength().AsDuration(), name)
		require.NoError(t, startFenced(ctx, client, "m"), "%s permits the start once armed", name)
	}
}

// A node agent that restarted lost its renewal number; it reads the number
// the handler's mvmd last applied and renews above it, which a renewal from 1
// would not.
func TestFencer_ArmRenewsAboveTheNumberTheHandlerLastApplied(t *testing.T) {
	ctx := context.Background()
	_, client := serveFencedRuntime(t)
	_, err := client.RenewDeadline(ctx, &v1alpha2.RenewDeadlineRequest{Length: durationpb.New(time.Minute), RenewalNumber: 7})
	require.NoError(t, err)
	fencer, err := NewFencer(Runtimes{"mvmd-light": client}, time.Hour, quietLog())
	require.NoError(t, err)

	require.NoError(t, fencer.Arm(ctx))

	st := deadlineOf(t, ctx, client)
	assert.Equal(t, uint64(8), st.GetLastRenewalNumber())
	assert.Equal(t, time.Hour, st.GetLength().AsDuration(), "the node agent's length took the place of the earlier client's")
}

// Run renews within each length, so a Machine runs on past the expiry the
// first renewal set; without Run the same deadline passes and its Machine is
// stopped.
func TestFencer_RunRenewsTheDeadlineBeforeItPasses(t *testing.T) {
	const length = 2 * time.Second
	for _, tc := range []struct {
		name  string
		run   bool
		phase v1alpha2.DeadlinePhase
		state v1alpha2.MachineState
	}{
		{"renewed", true, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED, v1alpha2.MachineState_MACHINE_STATE_RUNNING},
		{"not renewed", false, v1alpha2.DeadlinePhase_DEADLINE_PHASE_STOPPED_EVERYTHING, v1alpha2.MachineState_MACHINE_STATE_STOPPED},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, client := serveFencedRuntime(t)
			fencer, err := NewFencer(Runtimes{"mvmd-light": client}, length, quietLog())
			require.NoError(t, err)
			require.NoError(t, fencer.Arm(ctx))
			armedAt := time.Now()
			createFenced(t, ctx, client, "m")
			require.NoError(t, startFenced(ctx, client, "m"))
			if tc.run {
				go fencer.Run(ctx)
			}

			// The wait is for the clock to pass the expiry the first renewal set.
			time.Sleep(time.Until(armedAt.Add(length + length/2)))

			assert.Equal(t, tc.phase, deadlineOf(t, ctx, client).GetPhase())
			assert.Equal(t, tc.state, machineState(t, ctx, client, "m"))
		})
	}
}

// A handler whose mvmd did not answer at Arm is named in Arm's error and
// armed by Run once it answers, without waiting a whole period.
func TestFencer_RunArmsAHandlerThatDidNotAnswerAtArm(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, light := serveFencedRuntime(t)
	down, computer := serveFencedRuntime(t)
	down.down.Store(true)
	fencer, err := NewFencer(Runtimes{"mvmd-light": light, "mvmd-computer": computer}, time.Hour, quietLog())
	require.NoError(t, err)

	err = fencer.Arm(ctx)
	require.ErrorContains(t, err, "handler mvmd-computer")
	assert.NotContains(t, err.Error(), "handler mvmd-light")
	assert.Equal(t, v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED, deadlineOf(t, ctx, light).GetPhase())

	go fencer.Run(ctx)
	down.down.Store(false)

	// The deadline is inspected until the retry armed it; a period is 15
	// minutes, so an arming within a minute was the retry's.
	require.Eventually(t, func() bool {
		return deadlineOf(t, ctx, computer).GetPhase() == v1alpha2.DeadlinePhase_DEADLINE_PHASE_ARMED
	}, time.Minute, 100*time.Millisecond)
}

func TestNewFencer_RefusesALengthBelowZero(t *testing.T) {
	_, err := NewFencer(Runtimes{}, -time.Second, quietLog())
	require.Error(t, err)
}
