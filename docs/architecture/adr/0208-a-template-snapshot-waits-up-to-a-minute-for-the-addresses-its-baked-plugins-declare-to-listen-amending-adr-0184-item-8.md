# ADR 0208: A template snapshot waits up to a minute for the addresses its baked plugins declare to listen, amending ADR 0184 item 8

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0184](./0184-a-template-snapshot-bakes-the-plugins-that-start-services-made-when-prebaked-or-at-a-combinations-third-ask-in-a-day-within-a-disk-budget-and-a-snapshot-records-its-layers-amending-adr-0180-item-6-and-adr-0172-item-3.md) item 8 merges the baked plugins before the readiness wait of [ADR 0172](./0172-a-template-snapshot-is-made-once-per-node-by-the-node-agent-booting-the-template-in-a-machine-of-its-own-and-a-restore-from-it-gives-the-guest-a-new-hostname-and-machine-id-and-a-warm-pools-vm-waits-on-the-nodes-disk.md) item 3, which waits for the Machine to run with every probe passing. Apply plugins answers once the services' processes are started, and no probe covers a plugin: the Pod form takes none at Create Machine. The snapshot was therefore taken with the services started and not yet serving.

Measured on garam-dev (v0.1.0-dev.23, Firecracker, 2026-12-22, garamsh/mvmd#1129): a Sandbox restored from a combination with `display` refused TCP 6080 until about 3 seconds after its restore, though `websockify` was in the snapshot.

A plugin's config names its services as command lines and nothing about when they serve. The default plugins that are baked listen on TCP ports (`display`) and on a UNIX socket (`docker`).

## Decision

1. **A plugin declares where its services listen.** The config blob gains the optional `listens`, a list of `tcp:<port>` (on any of the guest's addresses) and `unix:<path>` (as the service binds it), which `mvmctl plugin build --listen` writes. The config's media type is unchanged: a node agent from before ignores the field.
2. **The snapshot is taken once every declared address listens.** After the merge, and before the wait of ADR 0172 item 3, the node agent reads the guest's `/proc/1/net/tcp`, `tcp6` and `unix` through Read file until each address of each baked plugin is there in the listening state. It connects to nothing, so no service meets a client before the snapshot.
3. **The wait is at most one minute, for all baked plugins together.** Past it the snapshot is taken as it is, and the node agent logs a warning naming the template, the Machine and each plugin's address that does not listen, or saying that the guest's tables could not be read. A Machine that stops running ends the wait, and no snapshot is made.
4. **A plugin that declares nothing is not waited for**, so one released before this decision is baked as it was.
5. **A restore waits for nothing new.** The wait is in the template's own Machine, and the node agent wakes claimed warm pool Sandboxes in a loop of its own, which a snapshot being made does not hold up.
6. **`display` declares `tcp:5900` and `tcp:6080`, and `docker` `unix:/var/run/docker.sock`**, the path `dockerd` binds by default (seen in `/proc/1/net/unix` with Docker 29.10.2). Both Features move to version 1.0.1, since a release builds only a version not yet published.

## What this amends

- ADR 0184 item 8: between the merge and the readiness wait comes the wait of item 2.

## Consequences

- A Sandbox restored from a combination whose plugins declare their addresses accepts connections there from its restore on.
- A plugin gains the wait only when it is built again with `--listen` and the template names the new digest, which is another key and so another snapshot.
- A node agent from before this decision ignores `listens` and snapshots such a plugin without waiting. The key does not tell the two apart, so after the node agent's upgrade that snapshot stays in use until its key changes or it is dropped.
- A service that never listens costs each making of its snapshot one minute, during which the node makes no other template snapshot.
- Listening is not serving: a service that listens before it can answer, or that listens on nothing, needs more than this declares. `dockerd` is one: it binds its socket before its engine is up, so a client right after a restore connects and may wait for the first answer.

## Signs the decision was wrong

- A restored Sandbox accepts a connection to a declared address and answers it late or with an error.
- The warning names services that do listen soon after it.
- Plugins whose services listen on nothing need a wait too.

## Options considered

- **A readiness command in the config.** It covers any service, but needs a program in every base or plugin, meets the service as a client, and leaves what it ran in the snapshot. The kernel's tables answer the case at hand.
- **A wait without a declaration, until the set of listening sockets stops changing.** It needs no new field, but a service slower than the quiet time is missed as now, and a plugin whose services listen on nothing gives no sign.
- **A probe on the template's Machine.** The runtime API takes probes at a create, before a plugin is attached, and the restored Machine would keep them.
- **No snapshot when a service does not listen.** One failing service would have every Sandbox of the combination merge its plugins after the restore, slower than a snapshot whose other services are up.
