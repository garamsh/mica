package app

import (
	"context"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/garamsh/mica/lib/telemetry"
)

// service is mica-controller's service.name in what it exports.
const service = "mica-controller"

// newTelemetry builds mica-controller's providers on controller-runtime's registry, the one its
// metrics address serves beside controller-runtime's own families (ADR 0161). workspace.md
// §mica-controller's telemetry catalogues the families mica-controller adds.
func newTelemetry(ctx context.Context) (*telemetry.Telemetry, error) {
	return telemetry.New(ctx, telemetry.Config{Service: service, Registry: ctrlmetrics.Registry})
}

// instrumentHook measures and traces each call of the webhook served at path, continuing the
// trace context the API server sends. The server is address, the webhook server's host and port,
// so that what a caller puts in its Host header is not a series of its own.
func instrumentHook(tel *telemetry.Telemetry, address, path string, hook http.Handler) http.Handler {
	return otelhttp.NewHandler(hook, "POST "+path,
		otelhttp.WithMeterProvider(tel.Meters),
		otelhttp.WithTracerProvider(tel.Tracers),
		otelhttp.WithPropagators(tel.Propagator),
		otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return r.Method + " " + path }),
		otelhttp.WithServerName(address),
	)
}

// shutdownTelemetry flushes what an OTLP exporter holds once mica-controller stops; ctx may have
// ended by then.
func shutdownTelemetry(ctx context.Context, tel *telemetry.Telemetry) {
	flush, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = tel.Shutdown(flush)
}
