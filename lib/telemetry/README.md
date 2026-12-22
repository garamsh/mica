# lib/telemetry

A program's OpenTelemetry meter and tracer providers, over the OpenTelemetry Go SDK ([ADR 0161](../../docs/architecture/adr/0161-every-program-of-mica-makes-its-metrics-and-spans-through-the-opentelemetry-sdk-of-lib-telemetry-serves-them-to-prometheus-and-pushes-them-over-otlp-only-when-the-otel-environment-names-an-exporter.md)).

- `telemetry.New(ctx, telemetry.Config{Service, Version, Registry})` returns the program's `Telemetry`: `Meters`, `Tracers` and the W3C `Propagator`. A program makes it once, at its composition site, with the registry it serves (from `lib/metrics.New`, or controller-runtime's for `mica-controller`), and passes the providers to what it instruments.
- `telemetry.NewTracing(ctx, service, version)` is the same for a program that serves no metrics, the shim: spans as `New` records them, and a `Meters` whose instruments record nothing.
- Every instrument made from `Meters` is a family of the registry, which the program serves with `lib/metrics.Serve`: the OpenTelemetry name with dots as underscores and the unit as a suffix, and `target_info` for the resource.
- `OTEL_METRICS_EXPORTER` and `OTEL_TRACES_EXPORTER` (`otlp` or `console`) add a pushed export through the SDK's `autoexport`, with the specification's `OTEL_EXPORTER_OTLP_*`, `OTEL_RESOURCE_ATTRIBUTES` and sampler variables. Unset or `none` pushes nothing and records no span. `OTEL_METRICS_EXPORTER=prometheus` is refused with `ErrPrometheusExporter`.
- `Shutdown` flushes and stops the exporters when the program ends.

Linked by micad (`daemon/internal/app`), `mica-node` (`host/cmd/mica-node`), the shim (`shim/internal/task`) and `mica-controller` (`controller/internal/app`).
