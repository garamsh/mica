# Measuring a Machine API's and a Sandbox's latency with mvm-bench

`mvm-bench`, in `tooling/bench`, measures how long a Machine API takes to bring a Machine up and to wake a stopped one, or how long a cluster takes to bring a Sandbox up and the node agent to wake it from memory, from the node's disk or by a connection, and writes a JSON report of the results. The measurement basis is the one fast-sandbox and other sandboxes are measured by: from a caller's call until its first answer comes back — here, from the create or the wake call until the Machine answers an exec of `true`. The `machine` backend (the default) runs the scenarios `cold` and `resume` on a Machine API; the `sandbox` backend runs them, and `disk` and `traffic`, on Sandboxes through the API server and the node API. Each scenario does `-runs` runs (10 by default) and reports the times by the nearest-rank method.

Checked by reading garamsh/mvmd at commit 48bd5fcdf227e451560f0ecdbdd74530eb6f6a7a with the changes of the pull request for #1081, and at 0342adb8 with those for #1185 and #1196. The command was built and its tests run against `lib/machineapi/machineapifake`, a fake of the Machine API served over mutual TLS, and against a fake API server and a fake node API in `tooling/bench/internal/bench`; nothing here was run against a real Machine API server or cluster yet, and no measurements are recorded yet — the Machine API's first values are taken on the operator's own PC, the Sandbox's on aurora's bot nodes.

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

Or at a cluster, the API server from the kubeconfig and the node API from each Sandbox:

```
./mvm-bench -backend sandbox -namespace bench \
  -image registry.example/bench@sha256:<64 hex digits> \
  -token /var/run/secrets/mvmd-node-api/token -ca node-api-ca.crt \
  -scenario cold,resume,disk,traffic -wake-port 30080:8080 \
  -out report.json
```

The server must speak TLS 1.3. On the `machine` backend `-cert` with `-key` makes the client speak mTLS, as the Machine API requires; on the `sandbox` backend the node API takes them, or a bearer token from the file `-token` (such as a ServiceAccount token of audience `mvmd-node-api`), or both ([ADR 0125](../architecture/adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md)). `-ca` names the PEM that issued the Machine API's or the node API's certificate, and without it the system roots judge the server. `-image` is required, `-url` on the `machine` backend and `-wake-port` for the `traffic` scenario; the rest keep their defaults:

| Flag | Default | What it is |
|---|---|---|
| `-backend` | machine | `machine`, a Machine API at `-url`, or `sandbox`, Sandboxes through the API server and the node API |
| `-url` | — | the Machine API's https URL |
| `-kubeconfig` | — | the `sandbox` backend's kubeconfig; `$KUBECONFIG`, `~/.kube/config` or the Pod's own ServiceAccount otherwise |
| `-namespace` | the kubeconfig's | the namespace the `sandbox` backend makes its Sandboxes in |
| `-runtime-class` | mvmd-light | the RuntimeClass of the Sandboxes |
| `-token` | — | a file holding the bearer token sent to the node API |
| `-wake-port` | — | `nodePort:guestPort` the `traffic` scenario's Sandbox is woken through |
| `-image` | — | the benchmark Machine's image, `repository@sha256:<64 hex digits>` |
| `-cert`, `-key` | — | the caller's TLS certificate and key; given together, or not at all |
| `-ca` | — | the PEM that issued the server's certificate; the system roots otherwise |
| `-cpu` | 1 | the benchmark Machine's CPUs |
| `-memory-bytes` | 268435456 | the benchmark Machine's memory in bytes |
| `-root-disk-bytes` | 1073741824 | the `machine` backend's Machine's root disk in bytes; a Sandbox has none of its own |
| `-runs` | 10 | how many runs each scenario does |
| `-scenario` | both | the scenarios, comma-separated: `cold`, `resume`, and on the `sandbox` backend `disk` and `traffic`; `both` is `cold,resume` |
| `-out` | stdout | where the JSON report goes |

The command exits 0 when the report is written, 1 when setup, the Machine API's `GET info` or the kubeconfig fails, and 2 for a flag it refuses. A `SIGINT` or `SIGTERM` ends the runs in progress; every Machine or Sandbox the run created is deleted either way.

### What the `sandbox` backend needs of the cluster

Each Sandbox (`agents.x-k8s.io/v1beta1`) has one container, `bench`, of `-image` on `-runtime-class`, requesting and limited to `-cpu` and `-memory-bytes`, with no ServiceAccount token, and the label `app.kubernetes.io/name: mvm-bench`, so a Sandbox a killed run left is found by it. The caller needs `create`, `get` and `delete` on `sandboxes` and `get` on `pods` in the namespace, and the node API's `sandbox.wake`, `sandbox.pause` and `sandbox.exec`. The node API endpoint is the one `mvm-node` writes on each Sandbox as `mvmd.garam.sh/node-endpoint`, so the bench reaches the node's address. The image runs `true`. For `disk`, `mvm-node` runs with a short `--disk-after` (seconds), since the scenario waits at most 120 s for the move, and `-memory-bytes` is above `--disk-sleep-memory`. For `traffic`, the guest listens on the guest port of `-wake-port` and answers a connection, and the node port is free on the nodes.

## What each scenario times

The **cold** scenario times a Machine's whole life: it creates a Machine or Sandbox named `bench-1`, `bench-2`, … and times each from its create call until its first exec answer comes back, polling every 50 ms until the exec succeeds or 120 s pass, then deletes it. On a Sandbox the poll first reads the node API endpoint the node agent writes once the Pod runs, so the time covers scheduling, the image and the VM's boot. The **resume** scenario creates one, `bench-resume`, and waits for its first exec answer once; every round after that puts it to sleep — the Machine API stops the Machine and the bench waits until it reports stopped, the node API pauses the Sandbox's VM in memory and answers once it is paused — which is not timed, and times the round from its wake call (the Machine API's start, the node API's `wake`) until its first exec answer comes back, on the same poll.

The **disk** scenario creates `bench-disk` and, every round, pauses it, waits — untimed, every 250 ms for at most 120 s — until its `mvmd.garam.sh/Sleep` condition is `True` with reason `NodeSnapshot`, which the node agent writes once `--disk-after` has moved the VM to the node's disk, and times the round from the node API's `wake` until its first exec answer. After each timed round it waits, untimed and on the same poll, until the Pod's container requests `-memory-bytes` again, with no `PodResizePending` or `PodResizeInProgress` and the kubelet's status of the container, where it reports one, holding it. The **traffic** scenario creates `bench-traffic` with `-wake-port` as its Pod's `mvmd.garam.sh/wake-ports`, and every round pauses it, untimed, then times a connection to the node port at the node API endpoint's host, an HTTP/1.1 request for `/` and the first byte of any answer, which the node agent's wake proxy holds while it resumes the VM.

A run that fails is counted with its error and left out of the statistics; the report says how many failed.

## The report

The report is JSON. `backend` is the backend that ran; `info`, on the `machine` backend, is what the server's `GET info` answers of itself, its `version` and `specRelease`; `cold`, `resume`, `disk` and `traffic` hold the scenario that ran, a scenario chosen out being absent:

| Field | What it is |
|---|---|
| `runs` | the runs that succeeded |
| `failed` | the runs that failed, with their errors in `errors` |
| `p50_ms`, `p95_ms` | the median and the 95th percentile of the run times, by the nearest-rank method |
| `min_ms`, `max_ms` | the fastest and the slowest run |
| `run_ms` | every run's time in milliseconds, in run order |
| `memory_restored` | in `disk`, after how many timed rounds the Pod's memory request came back |
| `memory_errors` | in `disk`, what the Pod held after each of the others |

The times are wall-clock, from the client's call until the client's first successful exec answer or byte, so they carry the network's share too. ADR 0118 item 17 sets the targets: a wake from memory under 100 ms, from the node's disk under 500 ms.