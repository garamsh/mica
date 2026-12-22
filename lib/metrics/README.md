# lib/metrics

The Prometheus registry of a naru daemon and the listener that serves it, over `prometheus/client_golang`.

- `metrics.New()` returns the daemon's registry, with the Go and process collectors; a daemon makes it once, at its composition site.
- `metrics.Serve(ctx, addr, reg)` serves it at `/metrics` on plain HTTP until `ctx` ends.
- A daemon calls `Serve` on the address its `--metrics-addr` flag or its configuration names, and serves nothing when that is empty. naru's daemons define their metrics with `client_golang` types and register them on the registry; MICA's programs make OpenTelemetry instruments through `lib/telemetry`, which exposes them in the registry (ADR 0161).

Linked by the daemons of naru (`docs/architecture/naru/structure.md`) and by micad.
