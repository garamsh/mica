# ADR 0195: mica-node arms each handler's fencing deadline before it serves the shim and renews it a quarter length apart, so a VM outlives the node agent by at most one length

> Status: proposed
> Date: 2026-12-20

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

micad refuses Start and Restore while the node's fencing deadline is not armed (`runtime-api.md` §Fencing deadline, RA-155), and has no mode without it ([ADR 0162](./0162-there-is-no-mode-without-the-fencing-deadline-a-standalone-or-development-client-arms-it-once-with-a-long-length-which-the-node-holds-as-the-furthest-expiry-its-clock-can-count.md)). [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md), in what it amends of [ADR 0003](./0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md), made the node agent the client that renews, with the deadline above the node agent's restart time. `mica-node` never called RenewDeadline, so the first Sandbox booted on a cluster node (v0.1.0-dev.10) had its Machine created and its start refused: `starting is not permitted: precondition failed: the fencing deadline is unarmed`. No test reached it: the node agent's tests run against an in-package fake runtime that does not check the deadline, and the e2e tests arm the deadline themselves.

micad sets no length of its own; the client chooses it (RA-151). Alternatives weighed:

- **Arm once with a long length, as a standalone client does (ADR 0162)** — rejected: a node whose node agent is gone for good would keep its VMs running with nothing fencing them, which ADR 0118 rules out.
- **Renew each VM's own fence ([ADR 0064](./0064-a-machine-created-fenced-has-a-fence-of-its-own-that-ends-only-its-vmm-when-it-lapses.md)) while its Pod is bound** — not chosen now: Start is refused while the node's deadline is not armed whatever a Machine's own fence says, so the node's deadline is needed first in any case, and tying a fence to the Pod's binding needs the API server, which a node agent without one does not reach.
- **Arm and renew the node's deadline of each handler's micad** — chosen.

## Decision

1. **`mica-node` is the client of the node's deadline on each handler's micad** (`mica-light`, `mica-computer`). It renews it once for each handler before it serves the shim API, so a Pod's first start finds it armed. Handlers are renewed concurrently, each call bounded by 10 seconds or the renewal period when that is shorter, so a handler that hangs delays neither the shim API nor the other handlers. A handler whose micad does not answer then is logged and tried again every 5 seconds, or every quarter length when that is shorter; the shim API is served meanwhile, and that handler's starts are refused until a renewal reaches it.
2. **The length is `--fencing-deadline`, 5 minutes by default, and a renewal goes out every quarter of it**, so up to three renewals in a row can fail before the deadline passes.
3. **The renewal number continues from micad's.** At its first renewal of a handler, `mica-node` reads the last applied number by Inspect deadline and renews above it (RA-152), so a node agent that restarted, or one that follows another client, is not refused as a replay. A renewal that another client's higher number left unapplied is retried above that number.
4. **The node agent ending ends nothing.** On SIGTERM it stops renewing and does not shorten the deadline. Its VMs run on until the last renewal's length passes: a node agent back within it renews and they live on (ADR 0118); one that is not leaves micad and each Machine's supervisor to stop every Machine by force at the expiry, its disks kept (RA-156, ADR 0003). A renewal that arms the deadline again after it passed is logged as a lapse and starts nothing; containerd learns of each stopped container through the shim API's Wait, as it does for any end of a VM.
5. **A renewal goes out only while the node agent reaches the API server.** `mica-node` renews a `coordination.k8s.io/v1` Lease of its own on the same period: one per node, in the node agent's namespace, named after the node, held by the node agent's Pod (`POD_NAME`), its duration the deadline's length. It renews a handler's deadline only if a renewal of that Lease succeeded within the last renewal period plus one retry interval; otherwise it renews none. A node cut off from the API server, while the control plane may already be rescheduling its Pods elsewhere, thus lets the deadline run out, and its VMs stop within one length of the last Lease renewal that succeeded. Once the Lease is renewed again, the next renewal arms the deadline again, as in item 4. A node agent that reaches no API server from its start (no in-cluster configuration, as in a standalone or the e2e run) has no Lease to renew, and renews ungated, warning so at startup.

## What this amends

- ADR 0118's amendment of ADR 0003 is met for the node's deadline, renewed only while the node agent reaches the API server (item 5). Its "renews each VM's deadline while its Pod is bound to the node, and stops when the API server no longer has the Pod" is met per node, not per VM: a node that cannot reach the API server stops renewing, and a VM whose Pod is deleted while the node agent runs is ended by the node agent's Delete, not by a lapse.

## Consequences

- A VM outlives a dead node agent by at most the length plus δ (ADR 0003); a node agent restart longer than the length, an upgrade pulling a slow image for one, stops every VM of the node.
- One renewal per handler every 75 seconds by default, each a durable write and a call to every supervisor on that micad (ADR 0003, renewal latency), and one Lease read and write per node on the API server at the same period.
- An API server unreachable from a node for longer than the length, a control-plane outage included, stops every VM of that node; the node agent's RBAC carries get, create and update on Leases in its namespace.
- A node whose operator arms the deadline by hand with a longer length loses it at the node agent's next renewal, which sets the node agent's length.

## Signs the decision was wrong

- Node agent restarts, upgrades included, regularly take longer than 5 minutes, and nodes lose every VM on them.
- Renewals fail often enough under load that deadlines pass with the node agent running.
- Control-plane outages shorter than a node's useful life but longer than the length stop VMs that nothing else would have replaced.
- A Pod deleted from the API server while the node agent cannot act leaves its VM running long enough to matter, which a per-VM fence tied to the Pod would have bounded.
