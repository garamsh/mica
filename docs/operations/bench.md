# Measuring a Machine API's latency with mvm-bench

`mvm-bench`, in `tooling/bench`, measures how long a Machine API takes to bring a Machine up and to wake a stopped one, and writes a JSON report of the results. The measurement basis is the one fast-sandbox and other sandboxes are measured by: from a caller's call until its first answer comes back — here, from the create or the start call until the Machine answers an exec of `true`. Two scenarios run, `cold` and `resume`; each does `-runs` runs (10 by default) and reports the times by the nearest-rank method.

Checked by reading garamsh/mvmd at commit 48bd5fcdf227e451560f0ecdbdd74530eb6f6a7a with the changes of the pull request for #1081. The command was built and its tests run against `lib/machineapi/machineapifake`, a fake of the Machine API served over mutual TLS; nothing here was run against a real Machine API server yet, and no measurements are recorded yet — the first values are taken on the operator's own PC.

## Build and run

From the repository root:

```
cd tooling/bench && go build ./cmd/mvm-bench
```

Then point it at a server and an image:

```
./mvm-bench -url https://10.0.0.1:7600 \
  -image registry.example/mvmd-node@sha256:<64 hex digits> \
  -cert caller.crt -key caller.key -ca ca.crt \
  -out report.json
```

The server must speak TLS 1.3 and answer the caller's certificate. `-cert` with `-key` makes the client speak mTLS, as the Machine API requires; `-ca` names the PEM that issued the server's certificate, and without it the system roots judge the server. `-url` and `-image` are required; the rest keep their defaults:

| Flag | Default | What it is |
|---|---|---|
| `-url` | — | the Machine API's https URL |
| `-image` | — | the benchmark Machine's image, `repository@sha256:<64 hex digits>` |
| `-cert`, `-key` | — | the caller's TLS certificate and key; given together, or not at all |
| `-ca` | — | the PEM that issued the server's certificate; the system roots otherwise |
| `-cpu` | 1 | the benchmark Machine's CPUs |
| `-memory-bytes` | 268435456 | the benchmark Machine's memory in bytes |
| `-root-disk-bytes` | 1073741824 | the benchmark Machine's root disk in bytes |
| `-runs` | 10 | how many runs each scenario does |
| `-scenario` | both | `cold`, `resume` or `both` |
| `-out` | stdout | where the JSON report goes |

The command exits 0 when the report is written and 1 when setup or the server's `GET info` fails. A `SIGINT` or `SIGTERM` ends the runs in progress; every Machine the run created is deleted either way.

## What each scenario times

The **cold** scenario times a Machine's whole life: it creates a Machine named `bench-1`, `bench-2`, … and times each from its create call until the Machine's first exec answer comes back, polling every 50 ms until the exec succeeds or 120 s pass, then deletes it. The **resume** scenario creates one Machine, `bench-resume`, and waits for its first exec answer once; every round after that stops the Machine, waits until it reports stopped — which is not timed — and times the round from its start call until its first exec answer comes back, on the same poll. A run that fails is counted with its error and left out of the statistics; the report says how many failed.

## The report

The report is JSON. `info` is what the server's `GET info` answers of itself, its `version` and `specRelease`; `cold` and `resume` hold the scenario that ran, a scenario chosen out being absent:

| Field | What it is |
|---|---|
| `runs` | the runs that succeeded |
| `failed` | the runs that failed, with their errors in `errors` |
| `p50_ms`, `p95_ms` | the median and the 95th percentile of the run times, by the nearest-rank method |
| `min_ms`, `max_ms` | the fastest and the slowest run |
| `run_ms` | every run's time in milliseconds, in run order |

The times are wall-clock, from the client's call until the client's first successful exec answer, so they carry the network's share too.