// Package telemetry gives a program its OpenTelemetry meter and tracer providers: the one place
// mvmd's programs name the OpenTelemetry SDK, its Prometheus exporter and its OTLP exporters, so
// every program exports the same way (ADR 0161).
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/contrib/exporters/autoexport"
	"go.opentelemetry.io/otel/attribute"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

// The environment variables of the OpenTelemetry specification this package reads. Every other
// OTEL_ variable the SDK and the OTLP exporters read (the endpoint, headers, protocol, resource
// attributes, the sampler) applies as the specification states.
const (
	// TracesExporter selects where spans go: "otlp" or "console". Unset, empty or "none" exports
	// none and records none.
	TracesExporter = "OTEL_TRACES_EXPORTER"
	// MetricsExporter selects where metrics are pushed besides the Prometheus registry: "otlp" or
	// "console". Unset, empty or "none" pushes none.
	MetricsExporter = "OTEL_METRICS_EXPORTER"
)

// ErrPrometheusExporter is returned for OTEL_METRICS_EXPORTER=prometheus: a program's Prometheus
// exposition is the registry it serves on its own metrics address, not a second listener.
var ErrPrometheusExporter = errors.New(MetricsExporter + "=prometheus is not taken: the program serves its Prometheus exposition at its metrics address")

// Config names the program the telemetry describes and the registry its metrics are exposed in.
type Config struct {
	// Service is the program's name, the resource's service.name.
	Service string
	// Version is the program's version, the resource's service.version; empty leaves it out.
	Version string
	// Registry is the Prometheus registry the program serves; every instrument of the meter
	// provider is exposed in it.
	Registry *prometheus.Registry
}

// Telemetry is a program's providers. A program makes it once, at its composition site, passes the
// providers to what it instruments, and shuts it down when it ends.
type Telemetry struct {
	// Meters is the meter provider every instrument of the program is made from.
	Meters metric.MeterProvider
	// Tracers is the tracer provider; it records nothing unless OTEL_TRACES_EXPORTER names an
	// exporter.
	Tracers trace.TracerProvider
	// Propagator reads and writes the W3C trace context and baggage of a request.
	Propagator propagation.TextMapPropagator

	shutdown []func(context.Context) error
}

// New builds the providers from cfg and the process's environment. The meter provider always feeds
// cfg.Registry; an OTLP or console metric exporter and any span exporter are added only when the
// environment names one, so a program with no OTEL_ variables set pushes nothing and records no
// span.
func New(ctx context.Context, cfg Config) (*Telemetry, error) {
	if cfg.Service == "" || cfg.Registry == nil {
		return nil, errors.New("telemetry: a service name and a registry are required")
	}
	attrs := []attribute.KeyValue{attribute.String("service.name", cfg.Service)}
	if cfg.Version != "" {
		attrs = append(attrs, attribute.String("service.version", cfg.Version))
	}
	res, err := resource.New(ctx, resource.WithFromEnv(), resource.WithTelemetrySDK(), resource.WithAttributes(attrs...))
	if err != nil {
		return nil, fmt.Errorf("telemetry: resource: %w", err)
	}
	t := &Telemetry{Propagator: propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})}

	prom, err := otelprom.New(otelprom.WithRegisterer(cfg.Registry))
	if err != nil {
		return nil, fmt.Errorf("telemetry: Prometheus exporter: %w", err)
	}
	readers := []sdkmetric.Option{sdkmetric.WithResource(res), sdkmetric.WithReader(prom)}
	if pushed := os.Getenv(MetricsExporter); pushed != "" && pushed != "none" {
		if pushed == "prometheus" {
			return nil, ErrPrometheusExporter
		}
		r, err := autoexport.NewMetricReader(ctx)
		if err != nil {
			return nil, fmt.Errorf("telemetry: %s: %w", MetricsExporter, err)
		}
		readers = append(readers, sdkmetric.WithReader(r))
	}
	meters := sdkmetric.NewMeterProvider(readers...)
	t.Meters, t.shutdown = meters, append(t.shutdown, meters.Shutdown)

	t.Tracers = tracenoop.NewTracerProvider()
	if traced := os.Getenv(TracesExporter); traced != "" && traced != "none" {
		e, err := autoexport.NewSpanExporter(ctx)
		if err != nil {
			_ = t.Shutdown(ctx)
			return nil, fmt.Errorf("telemetry: %s: %w", TracesExporter, err)
		}
		tracers := sdktrace.NewTracerProvider(sdktrace.WithResource(res), sdktrace.WithBatcher(e))
		t.Tracers, t.shutdown = tracers, append(t.shutdown, tracers.Shutdown)
	}
	return t, nil
}

// Shutdown flushes what the exporters hold and stops them. The registry keeps the collector the
// meter provider registered, which reports nothing once the provider is shut down.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	var errs []error
	for _, f := range t.shutdown {
		errs = append(errs, f(ctx))
	}
	t.shutdown = nil
	return errors.Join(errs...)
}
