# Measuring a Sandbox's latency with mica-bench

`mica-bench`, in `tooling/bench`, measures how long a cluster takes to bring a Sandbox up and the node agent to wake it from memory, from the node's disk, by a connection or from `Suspended`, and writes a JSON report of the results. The measurement basis is the one fast-sandbox and other sandboxes are measured by: from a caller's call until its first answer comes back — here, from the create or the wake call until the Machine answers an exec of `true`. It runs the scenarios `cold`, `resume`, `disk` and `traffic` on Sandboxes through the API server and the node API. Its `machine` backend, which ran `cold` and `resume` on a Machine API, was removed with the Machine API (garamsh/mica#1148). Each scenario does `-runs` runs (10 by default) and reports the times by the nearest-rank method.

Checked by reading garamsh/mica at commit 48bd5fcdf227e451560f0ecdbdd74530eb6f6a7a with the changes of the pull request for #1081, and at 0342adb8 with those for #1185 and #1196, and at 7e1910dc with those for #1090, and at 54b78cdbaa39fe6193cb5bf159547d3b0ff03835 with those for the traffic wait and round names of #1119. The command was built and its tests run against a fake API server and a fake node API in `tooling/bench/internal/bench`; those checks ran nothing against a real cluster. On 2026-12-21 `cold`, `resume`, `traffic` and `suspend` ran on garam-dev with MICA v0.1.0-dev.20, and their numbers are in [a comment on garamsh/mica#1119](https://github.com/garamsh/mica/issues/1119#issuecomment-7926904546). `disk` has not run there, since garam-dev sets no `--disk-after`.

## Build and run

From the repository root:

```
cd tooling/bench && go build ./cmd/mica-bench
```

Then point it at a cluster, the API server from the kubeconfig and the node API from each Sandbox:

```
./mica-bench -namespace bench \
  -image registry.example/bench@sha256:<64 hex digits> \
  -token /var/run/secrets/sandbox-node-api/token -ca node-api-ca.crt \
  -scenario cold,resume,disk,traffic -wake-port 30080:8080 \
  -out report.json
```

The server must speak TLS 1.3. The node API takes a client certificate, `-cert` with `-key`, or a bearer token from the file `-token` (such as a ServiceAccount token of audience `sandbox-node-api`), sent only to an `https` node endpoint, or both ([ADR 0125](../architecture/adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md)). `-ca` names the PEM that issued the node API's certificate, and without it the system roots judge the server. `-image` is required, and `-wake-port` for the `traffic` scenario; the rest keep their defaults:

| Flag | Default | What it is |
|---|---|---|
| `-kubeconfig` | — | the kubeconfig; `$KUBECONFIG`, `~/.kube/config` or the Pod's own ServiceAccount otherwise |
| `-namespace` | the kubeconfig's | the namespace the Sandboxes are made in |
| `-runtime-class` | mica-light | the RuntimeClass of the Sandboxes |
| `-token` | — | a file holding the bearer token sent to the node API |
| `-wake-port` | — | `nodePort:guestPort` the `traffic` scenario's Sandbox is woken through |
| `-image` | — | the benchmark Machine's image, `repository@sha256:<64 hex digits>` |
| `-cert`, `-key` | — | the caller's TLS certificate and key; given together, or not at all |
| `-ca` | — | the PEM that issued the server's certificate; the system roots otherwise |
| `-cpu` | 1 | the benchmark Machine's CPUs |
| `-memory-bytes` | 268435456 | the benchmark Machine's memory in bytes |
| `-runs` | 10 | how many runs each scenario does |
| `-scenario` | both | the scenarios, comma-separated: `cold`, `resume`, `disk`, `traffic` and `suspend`; `both` is `cold,resume` |
| `-out` | stdout | where the JSON report goes |

The command exits 0 when the report is written, 1 when setup or the kubeconfig fails, and 2 for a flag it refuses. A `SIGINT` or `SIGTERM` ends the runs in progress; every Machine or Sandbox the run created is deleted either way.

### What it needs of the cluster

Each Sandbox (`agents.x-k8s.io/v1beta1`) has one container, `bench`, of `-image` on `-runtime-class`, requesting and limited to `-cpu` and `-memory-bytes`, with no ServiceAccount token, and the label `app.kubernetes.io/name: mica-bench`, so a Sandbox a killed run left is found by it. The caller needs `create`, `get` and `delete` on `sandboxes` and `get` on `pods` in the namespace, and the node API's `sandbox.wake`, `sandbox.pause` and `sandbox.exec`. The node API endpoint is the one `mica-node` writes on each Sandbox as `sandbox.garam.sh/node-endpoint`, so the bench reaches the node's address. The image runs `true`. For `disk`, `mica-node` runs with a short `--disk-after` (seconds), since the scenario waits at most 120 s for the move, and `-memory-bytes` is above `--disk-sleep-memory`. For `traffic`, the guest listens on the guest port of `-wake-port` and answers a connection, and the node port is free on the nodes.

## What each scenario times

The **cold** scenario times a Sandbox's whole life: it creates a Sandbox named `bench-1`, `bench-2`, … and times each from its create call until its first exec answer comes back, polling every 50 ms until the exec succeeds or 120 s pass, then deletes it. The poll first reads the node API endpoint the node agent writes once the Pod runs, so the time covers scheduling, the image and the VM's boot. The **resume** scenario creates one, `bench-resume`, and waits for its first exec answer once; every round after that puts it to sleep — the node API pauses the Sandbox's VM in memory and answers once it is paused — which is not timed, and times the round from the node API's `wake` until its first exec answer comes back, on the same poll.

The **disk** scenario creates `bench-disk` and, every round, pauses it, waits — untimed, every 250 ms for at most 120 s — until its `sandbox.garam.sh/Sleep` condition is `True` with reason `NodeSnapshot`, which the node agent writes once `--disk-after` has moved the VM to the node's disk, and times the round from the node API's `wake` until its first exec answer. After each timed round it waits, untimed and on the same poll, until the Pod's container requests `-memory-bytes` again, with no `PodResizePending` or `PodResizeInProgress` and the kubelet's status of the container, where it reports one, holding it. The **traffic** scenario creates `bench-traffic` with `-wake-port` as its Pod's `sandbox.garam.sh/wake-ports`, waits for its first exec answer and then, untimed and for at most 120 s, until a request to the node port is answered, since the image's process may not listen yet when an exec answers. Every round pauses it, untimed, then times a connection to the node port at the node API endpoint's host, an HTTP/1.1 request for `/` and the first byte of any answer, which the node agent's wake proxy holds while it resumes the VM.

The **suspend** scenario creates `bench-suspend` and, every round, sets its `spec.operatingMode` to `Suspended` and waits — untimed, every 250 ms for at most 120 s — until its Pod is gone and the Sandbox carries the annotation `sandbox.garam.sh/suspend-snapshot`, which the node agent writes once the VM's snapshot is taken ([ADR 0187](../architecture/adr/0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md)), then times the round from setting `spec.operatingMode` back to `Running` until its first exec answer, on the cold scenario's poll, which covers the controller's new Pod, scheduling to the pinned node and the restore.

A run that fails is counted with its error and left out of the statistics; the report says how many failed, and in `resume`, `disk`, `traffic` and `suspend` each failed round's error names it, as `round 1 of 10`. A poll stops at once on a node API answer no retry changes — a 4xx other than 404, 409 and 429, the ones a Sandbox still starting is answered with — and on a `-token` the node endpoint would carry over plain `http`, which is not sent.

## The report

The report is JSON. `backend` is the backend that ran, `sandbox`; `cold`, `resume`, `disk`, `traffic` and `suspend` hold the scenario that ran, a scenario chosen out being absent:

| Field | What it is |
|---|---|
| `runs` | the runs that succeeded |
| `failed` | the runs that failed, with their errors in `errors` |
| `p50_ms`, `p95_ms` | the median and the 95th percentile of the run times, by the nearest-rank method; absent when no run succeeded |
| `min_ms`, `max_ms` | the fastest and the slowest run; absent when no run succeeded |
| `run_ms` | every run's time in milliseconds, in run order |
| `delete_errors` | the deletes that failed, each leaving a Sandbox behind with the label `app.kubernetes.io/name: mica-bench` |
| `memory_restored` | in `disk`, after how many timed rounds the Pod's memory request came back |
| `memory_errors` | in `disk`, what the Pod held after each of the others |

The times are wall-clock, from the client's call until the client's first successful exec answer or byte, so they carry the network's share too. ADR 0118 item 17 sets the targets: a wake from memory under 100 ms, from the node's disk under 500 ms.