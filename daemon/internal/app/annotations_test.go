package app_test

import (
	"bytes"
	"context"
	"net"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/mem"
	grpcstatus "google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	fencingmemory "github.com/garamsh/mica/daemon/internal/fencing/memory"
	"github.com/garamsh/mica/lib/runtimeapi/v1alpha2"
)

// A Machine's annotations survive the daemon restarting from its state
// directory, whether the Machine was Created, Running or Stopped: the wired
// daemon answers them byte for byte from Inspect and List (ADR 0073). A Machine
// that was Running has its VMM ended with the daemon and is Stopped after.
func TestAnnotations_TheWiredDaemonAnswersThemAfterARestart(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	clock := fencingmemory.NewClock("boot-1")
	annotations := map[string]string{
		"spec":  `{"image":"repo@sha256:0123","env":{"A":"b"}}`,
		"empty": "",
		"text":  "line\nbreak \u2028 ключ \xf0\x9f\x92\xa9",
	}
	// The ids are the ones startOnClock keeps the root disks of.
	const created, running, stopped = "plain", "restart", "was-stopped"

	first := startOnClock(t, cfg, clock, false)
	var req *v1alpha2.CreateMachineRequest
	for _, id := range []string{created, running, stopped} {
		req = create(id)
		req.Annotations = annotations
		got, err := first.client.CreateMachine(ctx, req)
		require.NoError(t, err)
		require.Equal(t, annotations, got.GetMachine().GetAnnotations(), "the setup: Create answered them")
	}
	renew(t, first, 1)
	for _, id := range []string{running, stopped} {
		_, err := first.client.StartMachine(ctx, &v1alpha2.StartMachineRequest{MachineId: id})
		require.NoError(t, err)
	}
	_, err := first.client.StopMachine(ctx, &v1alpha2.StopMachineRequest{MachineId: stopped})
	require.NoError(t, err)
	require.Equal(t, v1alpha2.MachineState_MACHINE_STATE_RUNNING, stateOfMachine(t, first, running), "the setup")
	first.shutdown(t)

	second := startOnClock(t, cfg, clock, true)
	for _, id := range []string{created, running, stopped} {
		got, err := second.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: id})
		require.NoError(t, err)
		assert.Equal(t, annotations, got.GetMachine().GetAnnotations(), "Inspect of %s", id)
	}
	listed, err := second.client.ListMachines(ctx, &v1alpha2.ListMachinesRequest{})
	require.NoError(t, err)
	require.Len(t, listed.GetMachines(), 3)
	for _, m := range listed.GetMachines() {
		assert.Equal(t, annotations, m.GetAnnotations(), "List of %s", m.GetId())
	}

	// The request is kept too: a repeat with other annotations is a conflict
	// after the restart, and the same one repeats.
	_, err = second.client.CreateMachine(ctx, req)
	assert.NoError(t, err, "control: the same request repeats")
	req.Annotations = map[string]string{"spec": "other"}
	_, err = second.client.CreateMachine(ctx, req)
	assert.Error(t, err)
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_CONFLICT, v1alpha2.KindOf(err))
}

// Annotations are proto3 strings, so text that is not UTF-8 never reaches the
// handler over gRPC. The Go client fails at its own marshal and sends nothing;
// bytes sent raw are refused by the server's unmarshal before the handler,
// with the code grpc-go gives that, which is not InvalidArgument. Neither
// creates a Machine.
func TestAnnotations_ANonUTF8AnnotationNeverReachesTheHandler(t *testing.T) {
	ctx := context.Background()
	n := startOnClock(t, testConfig(t), fencingmemory.NewClock("boot-1"), false)

	req := create("m")
	req.Annotations = map[string]string{"k": "\xff"}
	_, err := n.client.CreateMachine(ctx, req)
	require.Error(t, err)
	assert.Equal(t, codes.Internal, grpcstatus.Code(err), "the Go client's marshal: %v", err)

	// The same request with a value that marshals, its byte then replaced.
	req.Annotations = map[string]string{"k": "\x7f"}
	wire, err := proto.Marshal(req)
	require.NoError(t, err)
	require.Equal(t, 1, bytes.Count(wire, []byte{0x7f}), "the setup: one byte to replace")
	wire = bytes.Replace(wire, []byte{0x7f}, []byte{0xff}, 1)
	conn, err := grpc.NewClient("passthrough:///"+n.cfg.Socket.Path,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, addr string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", addr)
		}))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	var out []byte
	err = conn.Invoke(ctx, v1alpha2.RuntimeService_CreateMachine_FullMethodName, &wire, &out, grpc.ForceCodecV2(rawCodec{}))
	require.Error(t, err)
	assert.Equal(t, codes.Internal, grpcstatus.Code(err), "the server's unmarshal: %v", err)
	assert.Contains(t, err.Error(), "UTF-8")

	_, err = n.client.InspectMachine(ctx, &v1alpha2.InspectMachineRequest{MachineId: "m"})
	assert.Equal(t, v1alpha2.OutcomeKind_OUTCOME_KIND_NOT_FOUND, v1alpha2.KindOf(err), "nothing was created")
}

// rawCodec sends and receives bytes as they are, under the name "proto" so the
// server decodes what it gets with its own codec.
type rawCodec struct{}

func (rawCodec) Name() string { return "proto" }
func (rawCodec) Marshal(v any) (mem.BufferSlice, error) {
	return mem.BufferSlice{mem.SliceBuffer(*v.(*[]byte))}, nil
}

func (rawCodec) Unmarshal(data mem.BufferSlice, v any) error {
	*v.(*[]byte) = data.Materialize()
	return nil
}
