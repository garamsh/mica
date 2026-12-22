# ADR 0161: Every program of MICA makes its metrics and spans through the OpenTelemetry SDK of lib/telemetry, serves them to Prometheus and pushes them over OTLP only when the OTEL environment names an exporter

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 16 asks for OpenTelemetry and Prometheus from every program, OTLP tracing included, and garamsh/mica#843 asks for both exports, names that follow OpenTelemetry's semantic conventions, a catalogue, and tracing off by default. micad's daemon served no metrics. naru's daemons serve `/metrics` from `lib/metrics`, a `client_golang` registry with the Go and process collectors, and name their own families with `client_golang` types (`stack-go.md` §5 names `client_golang` for metrics and `go.opentelemetry.io/otel` for tracing).

Three shapes were weighed. Instruments in `client_golang`, bridged to OTLP by OpenTelemetry's Prometheus bridge: Prometheus names first, OpenTelemetry names only by translation, and the bridge reads the registry at each push. Two sets of instruments, one per export: every measurement written twice. Instruments in the OpenTelemetry API, read by the SDK's Prometheus exporter into the `client_golang` registry and by an OTLP reader when one is asked for: one set, named as the semantic conventions name them, and the registry and its listener stay `lib/metrics`'.

## Decision

1. **A program's instruments are OpenTelemetry instruments.** It makes them from the meter provider `lib/telemetry.New` returns, named `<program>.<thing>` with OpenTelemetry's units and attributes, or under a semantic convention where one covers the thing (`rpc.server.call.duration` for a gRPC server, from OpenTelemetry's own gRPC instrumentation).
2. **The Prometheus exposition is the program's `lib/metrics` registry.** `lib/telemetry` registers the SDK's Prometheus exporter in it, so every instrument is a family there (dots as underscores, the unit as a suffix, `target_info` for the resource), beside the Go and process collectors, and the program serves it with `lib/metrics.Serve` on the address its configuration or flags name, nothing when none is named.
3. **OTLP is chosen by the OpenTelemetry environment, and off by default.** `OTEL_METRICS_EXPORTER` and `OTEL_TRACES_EXPORTER` take `otlp` or `console` through the SDK's `autoexport`, with every `OTEL_EXPORTER_OTLP_*`, `OTEL_RESOURCE_ATTRIBUTES` and sampler variable as the specification states; unset or `none` pushes nothing and records no span. `OTEL_METRICS_EXPORTER=prometheus` is refused, since a second listener would duplicate item 2.
4. **The providers are passed, not global.** A program holds its `Telemetry` at its composition site and hands the meter provider, the tracer provider and the W3C propagator to what it instruments, and shuts them down when it ends.
5. **Each program's catalogue is a table in the document of the interface it serves, checked by a test.** micad's is runtime-api.md §Telemetry, and a test of the wired daemon compares the families it serves with that table. The telemetry is not part of the interface's version or conformance test.

## Consequences

- One instrument feeds both exports, and its name in Prometheus follows from its OpenTelemetry name, so the catalogue lists both and a dashboard written for either reads the same measurement.
- `stack-go.md` §5's "Metrics: `prometheus/client_golang`. Define the registry once." still holds for the registry and its listener; the instruments are no longer `client_golang` types. naru's daemons keep their `client_golang` families until they are removed (garamsh/mica#1148) or rewritten.
- A program gains the OpenTelemetry SDK, its Prometheus exporter and the OTLP exporters as dependencies, at the versions the rest of `go.work` already requires.
- Instrumenting `mica-node`, the shim and `mica-controller` is the same three steps (`lib/telemetry.New`, instruments, a catalogue); `mica-controller`'s controller-runtime registry is its own, so its exporter is registered there.

## Signs the decision was wrong

- A dashboard or alert needs a Prometheus-only shape the exporter's translation cannot give (a family name or label the translation changes, or exemplars), and programs start keeping `client_golang` families beside the instruments.
- An operator needs OTLP on by a configuration file rather than the environment, as on a node where micad's environment is not the operator's to set, and every program grows its own setting for it.
- The SDK's collection of observable instruments at each scrape costs enough that a scrape of a busy node is felt in its calls.

## Notes

- 2026-12-17 (garamsh/mica#1187): the shim serves no metrics. It is a process of one Pod that lives as long as the Pod and has no address a scraper could find, and every shim API call it makes is already measured by the node agent's `rpc.server.call.duration`; a pushed metric would add only a series per Pod. It records spans only: `lib/telemetry.NewTracing` gives it a tracer provider as `New` does and a meter provider that records nothing, whatever `OTEL_METRICS_EXPORTER` says, and it reads `OTEL_TRACES_EXPORTER` from the environment containerd starts it with. Its catalogue (shim-api.md §Telemetry) lists its spans.
- 2026-12-17 (garamsh/mica#1187): `lib/telemetry.Config.Registry` is a `prometheus.Registerer`, so item 2's registry is, for `mica-controller`, controller-runtime's `metrics.Registry`, served on `--metrics-bind-address` beside controller-runtime's own families. The node agent's metrics address is `metricsAddress` in the YAML file of ADR 0158. The catalogues of item 5 for the node agent and `mica-controller` are in workspace.md, the document of the Pod workspace they serve, since neither has a document of its own interface that holds its program.
