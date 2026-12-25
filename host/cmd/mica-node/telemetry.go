package main

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/garamsh/mica/host/internal/node"
	"github.com/garamsh/mica/lib/telemetry"
)

// newTelemetry builds the node agent's providers on reg, the registry its
// metrics address serves (ADR 0161): its own instruments, and those of the
// node API, the shim API and the runtime API's calls, which the options
// below put on their servers and clients. workspace.md §The node agent's
// telemetry catalogues them.
func newTelemetry(ctx context.Context, reg *prometheus.Registry) (*telemetry.Telemetry, error) {
	return telemetry.New(ctx, telemetry.Config{Service: "mica-node", Version: node.Version, Registry: reg})
}

// runtimeDialOptions measure and trace each runtime API call the node agent
// makes, sending the call's W3C trace context to micad.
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
// The server is address, the one the node API is served on, so that what a
// caller puts in its Host header is not a series of its own; and a call whose
// route ends in a wildcard, the port proxy's, carries its route as url.path,
// since the rest of its path is the guest app's and may hold what the app
// keeps secret. No call's span carries its query, which holds guest paths and,
// on the port proxy, whatever the guest app takes there.
func nodeAPIMiddleware(tel *telemetry.Telemetry, address string) func(http.Handler) http.Handler {
	return func(h http.Handler) http.Handler {
		return hideQuery(otelhttp.NewHandler(restoreQuery(shortenProxiedPath(h)), "node API",
			otelhttp.WithMeterProvider(tel.Meters),
			otelhttp.WithTracerProvider(tel.Tracers),
			otelhttp.WithPropagators(tel.Propagator),
			otelhttp.WithSpanNameFormatter(spanName),
			otelhttp.WithServerName(address),
		))
	}
}

// queryKey is the context key of the query hideQuery takes off a call.
type queryKey struct{}

// hideQuery passes h each call without its query, which OpenTelemetry's HTTP
// instrumentation would put on the call's span; restoreQuery, inside it, puts
// the query back.
func hideQuery(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bare := r.WithContext(context.WithValue(r.Context(), queryKey{}, r.URL.RawQuery))
		u := *r.URL
		u.RawQuery = ""
		bare.URL = &u
		h.ServeHTTP(w, bare)
	})
}

// restoreQuery gives h the query hideQuery took off the call.
func restoreQuery(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.URL.RawQuery, _ = r.Context().Value(queryKey{}).(string)
		h.ServeHTTP(w, r)
	})
}

// shortenProxiedPath has the span of a call whose route ends in a wildcard
// carry the route as its url.path in place of the path the caller sent. The
// route is known once h has served the call, and the span is still open then;
// a deferred set keeps the path off the span of a call whose handler panics.
func shortenProxiedPath(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if route := route(r); strings.HasSuffix(route, "...}") {
				trace.SpanFromContext(r.Context()).SetAttributes(attribute.String(urlPath, route))
			}
		}()
		h.ServeHTTP(w, r)
	})
}

// urlPath is the span attribute of OpenTelemetry's HTTP conventions that holds
// the path a call was sent to.
const urlPath = "url.path"

// route is the path part of the call's pattern, empty before it is known.
func route(r *http.Request) string {
	if i := strings.IndexByte(r.Pattern, '/'); i >= 0 {
		return r.Pattern[i:]
	}
	return ""
}

// spanName names a node API call's span as OpenTelemetry's HTTP
// conventions do: its method and its route once the route is known, and its
// method alone before.
func spanName(_ string, r *http.Request) string {
	if route := route(r); route != "" {
		return r.Method + " " + route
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
