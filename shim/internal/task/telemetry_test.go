package task_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/otelttrpc"
	"github.com/containerd/ttrpc"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/lib/shimapi/shimapifake"
	"github.com/garamsh/mvmd/lib/shimapi/v1alpha1"
	"github.com/garamsh/mvmd/lib/telemetry"
	"github.com/garamsh/mvmd/shim/internal/task"
)

// spanRow is the start of a row of shim-api.md §Telemetry's table: a span's name, with <Call>
// for the method, and its kind.
var spanRow = regexp.MustCompile("^\\| `([^`]+)` \\| `([^`]+)` \\|")

// spanCatalogue reads shim-api.md §Telemetry's table as "name kind" pairs.
func spanCatalogue(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "architecture", "shim-api.md"))
	require.NoError(t, err)
	var out []string
	in := false
	for l := range strings.SplitSeq(string(b), "\n") {
		switch {
		case l == "## Telemetry":
			in = true
		case in && strings.HasPrefix(l, "#"):
			in = false
		case in:
			if m := spanRow.FindStringSubmatch(l); m != nil {
				out = append(out, m[1]+" "+m[2])
			}
		}
	}
	require.NotEmpty(t, out, "shim-api.md §Telemetry has no catalogue")
	slices.Sort(out)
	return out
}

// listen listens on a Unix socket in a directory of its own.
func listen(t *testing.T) net.Listener {
	t.Helper()
	dir, err := os.MkdirTemp("", "shim-telemetry")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	l, err := net.Listen("unix", filepath.Join(dir, "s.sock"))
	require.NoError(t, err)
	return l
}

// A Task API call containerd traces is a server span of the shim that continues containerd's, each
// shim API call it makes a client span within it, and the node agent's server span continues that
// one; the shim's spans are exactly the kinds shim-api.md §Telemetry catalogues.
func TestTelemetry_ATaskCallIsTracedToTheNodeAgent(t *testing.T) {
	ctx := context.Background()
	spans := tracetest.NewSpanRecorder()
	tracers := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(spans))
	t.Cleanup(func() { _ = tracers.Shutdown(ctx) })
	propagator := propagation.TraceContext{}

	// The node agent, which continues the trace context the shim sends.
	nodeAgent := grpc.NewServer(grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithTracerProvider(tracers), otelgrpc.WithPropagators(propagator))))
	v1alpha1.RegisterShimServiceServer(nodeAgent, shimapifake.New())
	nodeLis := listen(t)
	go func() { _ = nodeAgent.Serve(nodeLis) }()
	t.Cleanup(nodeAgent.Stop)

	// The shim, as containerd's shim library serves it: its interceptor on the ttrpc server.
	svc := task.New(ctx, &recorder{}, func() {}, &telemetry.Telemetry{Meters: metricnoop.NewMeterProvider(), Tracers: tracers, Propagator: propagator})
	server, err := ttrpc.NewServer(ttrpc.WithUnaryServerInterceptor(svc.UnaryServerInterceptor()))
	require.NoError(t, err)
	require.NoError(t, svc.RegisterTTRPC(server))
	shimLis := listen(t)
	go func() { _ = server.Serve(ctx, shimLis) }()
	t.Cleanup(func() { _ = server.Close() })

	// containerd, which sends its trace context with each call.
	conn, err := net.Dial("unix", shimLis.Addr().String())
	require.NoError(t, err)
	client := ttrpc.NewClient(conn, ttrpc.WithUnaryClientInterceptor(otelttrpc.UnaryClientInterceptor(otelttrpc.WithTracerProvider(tracers), otelttrpc.WithPropagators(propagator))))
	t.Cleanup(func() { _ = client.Close() })
	// A context of its own: the shim's server goroutine above reads ctx.
	callCtx, containerd := tracers.Tracer("containerd").Start(ctx, "containerd")
	_, err = taskapi.NewTTRPCTaskClient(client).Create(callCtx, &taskapi.CreateTaskRequest{
		ID:      "pod-1",
		Bundle:  bundle(t, map[string]string{"io.kubernetes.cri.container-type": "sandbox", "io.kubernetes.cri.sandbox-id": "pod-1"}),
		Rootfs:  []*types.Mount{{Type: "overlay", Source: "overlay", Options: []string{"ro"}}},
		Options: options(t, "mvmd-light", nodeLis.Addr().String()),
	})
	require.NoError(t, err)
	containerd.End()

	byName := map[string]sdktrace.ReadOnlySpan{}
	var shimSpans []string
	for _, s := range spans.Ended() {
		assert.Equal(t, containerd.SpanContext().TraceID(), s.SpanContext().TraceID(), "%s is in containerd's trace", s.Name())
		key := s.Name() + " " + s.SpanKind().String()
		byName[key] = s
		if s.SpanKind() == trace.SpanKindServer && strings.HasPrefix(s.Name(), "containerd.task.") || s.SpanKind() == trace.SpanKindClient && strings.HasPrefix(s.Name(), "mvmd.shim.") {
			call := s.Name()[strings.LastIndexByte(s.Name(), '/')+1:]
			if p := strings.TrimSuffix(s.Name(), call) + "<Call> " + s.SpanKind().String(); !slices.Contains(shimSpans, p) {
				shimSpans = append(shimSpans, p)
			}
		}
	}
	slices.Sort(shimSpans)
	assert.Equal(t, spanCatalogue(t), shimSpans)

	taskSpan := byName["containerd.task.v3.Task/Create server"]
	require.NotNil(t, taskSpan, "spans: %v", byName)
	assert.Equal(t, byName["containerd.task.v3.Task/Create client"].SpanContext().SpanID(), taskSpan.Parent().SpanID(), "the shim continues containerd's span")
	shimCall := byName["mvmd.shim.v1alpha1.ShimService/Create client"]
	require.NotNil(t, shimCall, "spans: %v", byName)
	assert.Equal(t, taskSpan.SpanContext().SpanID(), shimCall.Parent().SpanID(), "the shim API call is within the Task API call")
	nodeCall := byName["mvmd.shim.v1alpha1.ShimService/Create server"]
	require.NotNil(t, nodeCall, "spans: %v", byName)
	assert.Equal(t, shimCall.SpanContext().SpanID(), nodeCall.Parent().SpanID(), "the node agent continues the shim's span")
}
