package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"google.golang.org/grpc"

	"github.com/garamsh/mvmd/host/internal/node"
	"github.com/garamsh/mvmd/lib/telemetry"
)

// newTelemetry builds the node agent's providers on reg, the registry its
// metrics address serves (ADR 0161): its own instruments, and those of the
// node API, the shim API and the runtime API's calls, which the options
// below put on their servers and clients. workspace.md §The node agent's
// telemetry catalogues them.
func newTelemetry(ctx context.Context, reg *prometheus.Registry) (*telemetry.Telemetry, error) {
	return telemetry.New(ctx, telemetry.Config{Service: "mvm-node", Version: node.Version, Registry: reg})
}

// runtimeDialOptions measure and trace each runtime API call the node agent
// makes, sending the call's W3C trace context to mvmd.
func runtimeDialOptions(tel *telemetry.Telemetry) []grpc.DialOption {
	return []grpc.DialOption{grpc.WithStatsHandler(otelgrpc.NewClientHandler(
		otelgrpc.WithMeterProvider(tel.Meters),
		otelgrpc.WithTracerProvider(tel.Tracers),
		otelgrpc.WithPropagators(tel.Propagator),
	))}
}

// shimServerOptions measure and trace each shim API call, continuing the
// trace context the shim sends.
func shimServerOptions(tel *telemetry.Telemetry) []grpc.ServerOption {
	return []grpc.ServerOption{grpc.StatsHandler(otelgrpc.NewServerHandler(
		otelgrpc.WithMeterProvider(tel.Meters),
		otelgrpc.WithTracerProvider(tel.Tracers),
		otelgrpc.WithPropagators(tel.Propagator),
	))}
}

// nodeAPIMiddleware measures and traces each node API call under its route,
// the call's pattern in lib/nodeapi, continuing the caller's trace context.
func nodeAPIMiddleware(tel *telemetry.Telemetry) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return otelhttp.NewHandler(h, "node API",
			otelhttp.WithMeterProvider(tel.Meters),
			otelhttp.WithTracerProvider(tel.Tracers),
			otelhttp.WithPropagators(tel.Propagator),
			otelhttp.WithSpanNameFormatter(spanName),
		)
	}
}

// spanName names a node API call's span as OpenTelemetry's HTTP
// conventions do: its method and its route once the route is known, and its
// method alone before.
func spanName(_ string, r *http.Request) string {
	if i := strings.IndexByte(r.Pattern, '/'); i >= 0 {
		return r.Method + " " + r.Pattern[i:]
	}
	return r.Method
}

// shutdownTelemetry flushes what an OTLP exporter holds once the node agent
// stops; ctx has ended by then.
func shutdownTelemetry(ctx context.Context, tel *telemetry.Telemetry) {
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tel.Shutdown(flush)
}
