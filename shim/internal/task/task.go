// Package task serves containerd's Task API (version 3) over ttrpc by
// forwarding each call to the node agent through the forward package, raising
// the task events containerd's CRI plugin follows a container by (ADR 0126,
// ADR 0154).
package task

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"

	taskapi "github.com/containerd/containerd/api/runtime/task/v3"
	"github.com/containerd/containerd/api/types/runtimeoptions/v1"
	"github.com/containerd/containerd/v2/pkg/shim"
	"github.com/containerd/otelttrpc"
	"github.com/containerd/ttrpc"
	"github.com/containerd/typeurl/v2"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/anypb"

	"github.com/garamsh/mica/lib/telemetry"
	"github.com/garamsh/mica/shim/internal/forward"
)

// BundleConfig is the file in a container's bundle that holds the handler
// configuration it was created with, for `containerd-shim-mica-v2 delete`.
const BundleConfig = "mica-shim.json"

var (
	_ shim.TTRPCService             = (*Service)(nil)
	_ shim.TTRPCServerUnaryOptioner = (*Service)(nil)
)

// Service is one shim process's Task API. It connects to the node agent on
// the first create, from the handler's options, and keeps the ids of the
// containers it serves only to know when it may exit (ADR 0154 item 3).
// Each Task API call is a span, and each shim API call it makes a span
// within it whose W3C trace context goes to the node agent (shim-api.md
// §Telemetry).
type Service struct {
	ctx       context.Context
	publisher Publisher
	shutdown  func()
	telemetry *telemetry.Telemetry

	mu         sync.Mutex
	fwd        *forward.Forwarder
	cfg        forward.Config
	containers map[string]struct{}
	// streams are the stdio paths of each exec registered and not yet ended.
	streams map[execKey]*streams
	// waits are the contexts of the Waits on each container and its execs that
	// are not yet answered, for its Delete to be answered after them.
	waits map[string][]context.Context
}

// New returns a Service whose events go to publisher and which calls shutdown
// once containerd asks it to exit and it serves no container. ctx carries the
// containerd namespace the events are published in, and its end stops the
// watches of running processes. tel's tracer provider and propagator trace
// each call.
func New(ctx context.Context, publisher Publisher, shutdown func(), tel *telemetry.Telemetry) *Service {
	return &Service{ctx: ctx, publisher: publisher, shutdown: shutdown, telemetry: tel, containers: map[string]struct{}{}, streams: map[execKey]*streams{}, waits: map[string][]context.Context{}}
}

// UnaryServerInterceptor makes each Task API call a server span that
// continues the trace context containerd sends; containerd's shim library
// puts it on the ttrpc server s is registered on.
func (s *Service) UnaryServerInterceptor() ttrpc.UnaryServerInterceptor {
	return otelttrpc.UnaryServerInterceptor(
		otelttrpc.WithTracerProvider(s.telemetry.Tracers),
		otelttrpc.WithPropagators(s.telemetry.Propagator),
		otelttrpc.WithMeterProvider(s.telemetry.Meters),
	)
}

// RegisterTTRPC serves s on server.
func (s *Service) RegisterTTRPC(server *ttrpc.Server) error {
	taskapi.RegisterTTRPCTaskService(server, s)
	return nil
}

// connect returns the forwarder, connecting it from the handler options of a
// create the first time. A shim process serves one Pod, so every create it
// receives names the same handler; one that names another is refused.
func (s *Service) connect(ctx context.Context, options *anypb.Any) (*forward.Forwarder, error) {
	cfg, err := handlerConfig(options)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fwd != nil {
		if cfg != s.cfg {
			return nil, status.Errorf(codes.InvalidArgument, "create: this shim serves runtime handler %q, not %q", s.cfg.RuntimeHandler, cfg.RuntimeHandler)
		}
		return s.fwd, nil
	}
	fwd, err := forward.Connect(ctx, cfg, grpc.WithStatsHandler(otelgrpc.NewClientHandler(
		otelgrpc.WithTracerProvider(s.telemetry.Tracers),
		otelgrpc.WithPropagators(s.telemetry.Propagator),
		otelgrpc.WithMeterProvider(s.telemetry.Meters),
	)))
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	s.fwd, s.cfg = fwd, cfg
	return fwd, nil
}

// forwarder returns the forwarder of a shim that has created a container.
func (s *Service) forwarder() (*forward.Forwarder, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fwd == nil {
		return nil, status.Error(codes.NotFound, "no container was created in this shim")
	}
	return s.fwd, nil
}

// handlerConfig loads the configuration file the runtime handler's options
// name (ADR 0126 item 3).
func handlerConfig(options *anypb.Any) (forward.Config, error) {
	if options == nil {
		return forward.Config{}, status.Error(codes.InvalidArgument, "create: the runtime handler has no options; its ConfigPath names the shim's configuration")
	}
	v, err := typeurl.UnmarshalAny(options)
	if err != nil {
		return forward.Config{}, status.Errorf(codes.InvalidArgument, "create: runtime options: %v", err)
	}
	opts, ok := v.(*runtimeoptions.Options)
	if !ok {
		return forward.Config{}, status.Errorf(codes.InvalidArgument, "create: runtime options are %T, not runtimeoptions.Options", v)
	}
	if opts.GetConfigPath() == "" {
		return forward.Config{}, status.Error(codes.InvalidArgument, "create: the runtime handler's options set no ConfigPath")
	}
	cfg, err := forward.LoadConfig(opts.GetConfigPath())
	if err != nil {
		return forward.Config{}, status.Errorf(codes.InvalidArgument, "create: %v", err)
	}
	return cfg, nil
}

// saveBundleConfig keeps cfg in the bundle for a later delete action.
func saveBundleConfig(bundle string, cfg forward.Config) error {
	if err := forward.SaveConfig(filepath.Join(bundle, BundleConfig), cfg); err != nil {
		return status.Errorf(codes.Internal, "create: %v", err)
	}
	return nil
}

// toStatus turns a forward error into the status containerd turns back into
// its own errdefs errors.
func toStatus(err error) error {
	if err == nil {
		return nil
	}
	if _, ok := status.FromError(err); ok {
		return err
	}
	for _, m := range []struct {
		sentinel error
		code     codes.Code
	}{
		{forward.ErrNotFound, codes.NotFound},
		{forward.ErrAlreadyExists, codes.AlreadyExists},
		{forward.ErrFailedPrecondition, codes.FailedPrecondition},
		{forward.ErrInvalid, codes.InvalidArgument},
	} {
		if errors.Is(err, m.sentinel) {
			return status.Error(m.code, err.Error())
		}
	}
	return status.Error(codes.Unknown, fmt.Sprint(err))
}
