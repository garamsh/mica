# ADR 0184: A template snapshot bakes the plugins that start services, made when prebaked or at a combination's third ask in a day within a disk budget, and a snapshot records its layers, amending ADR 0180 item 6 and ADR 0172 item 3

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 7 keys a template snapshot by the base image, the RuntimeClass, the VMM and Guest Agent versions and the digests of the plugins baked into it; a plugin of tools only is attached after a restore, one that starts services is baked; `mica.garam.sh/prebake` on a `SandboxTemplate` lists combinations to snapshot ahead, and the node agent also snapshots a combination restored three times in a day, within an operator's disk budget, dropping the least used first; a snapshot records which plugin each slot held and a restore attaches the same blobs, made present first. garamsh/mica#1127 builds it on what #1091 and #1124 left:

- [ADR 0172](./0172-a-template-snapshot-is-made-once-per-node-by-the-node-agent-booting-the-template-in-a-machine-of-its-own-and-a-restore-from-it-gives-the-guest-a-new-hostname-and-machine-id-and-a-warm-pools-vm-waits-on-the-nodes-disk.md) item 3 keys a template by the text of its `mica.garam.sh/plugins` annotation and each driver's name, version and CPU model, and its VM bakes nothing: the node agent's plugin pass ([ADR 0180](./0180-a-plugin-layer-is-a-read-only-file-named-by-its-digest-that-many-machines-attach-and-the-runtime-api-applies-plugins-and-starts-with-hardware-amending-adr-0009.md)) attaches and merges every plugin after the restore.
- ADR 0180 item 6 refuses a snapshot of a Machine that holds a layer until a snapshot records them, so no VM with a plugin could be snapshotted, a template's included.
- Runtime info reports no Guest Agent version. The Guest Agent is the initrd a Driver boots, whose SHA-256 the daemon's configuration already holds.

ADR 0122 item 7 also says that a rare combination boots once and is snapshotted then, which, read beside the three asks, leaves open what a combination's first two asks do; garamsh/mica#1127 records the reading taken here.

## Decision

1. **A snapshot records the layers its Machine holds, and a restore attaches them.** A snapshot of a Machine with layers is no longer refused: the snapshot's record keeps each layer's digest, size and filesystem UUID in the order attached, and a restore attaches the same digests in that order before the VMM starts, each found in the node's layer directory and checked as Attach layer checks it (RA-172). The VMM is given each layer as the drive the snapshot's VM had, read-only, under the disk ID `layer/<digest>`. A layer whose file is gone or fails a check is precondition failed naming the snapshot and the layer, and a node with no layer directory precondition failed naming `layers.directory`; nothing is restored. Inspect reports the restored Machine's layers.
2. **Runtime info reports each Driver's Guest Agent**: `DriverInfo.guest_agent_digest`, the hex SHA-256 of the initrd the Driver boots, empty when the configuration gives none.
3. **Release 9 of `v1alpha2`** carries items 1 and 2.
4. **The plugins a template bakes.** Of the plugin list that applies to a Sandbox (its own `mica.garam.sh/plugins`, or its SandboxTemplate's), a plugin is baked when it is enabled, pinned by digest, pulled, starts at least one service and needs neither nested virtualization nor a GPU, which a template's VM is not started with. Every other plugin is attached after the restore by the plugin pass, as before. A handler whose micad serves a release before 9, and a node agent without a plugin cache, bake nothing.
5. **The key.** ADR 0172 item 3's key holds, in place of the plugins annotation's text, the combination of baked plugins: each one's name and manifest digest in the list's order, empty for none; and each driver's entry gains its `guest_agent_digest`. The template's own snapshot is the empty combination. A plugin of tools only changes no key.
6. **When a combination is made.** A combination's snapshot is made, besides the template's own, when the template's `mica.garam.sh/prebake` lists it, or at a container create that is the combination's third ask in 24 hours. `mica.garam.sh/prebake` is a JSON array of at most 16 combinations, each a JSON array of 1 to 32 names of entries of the template's own `mica.garam.sh/plugins`, each name once; a value not of that form is logged and ignored. It is read at a create of a Sandbox of the template, since the key needs the run configuration a Sandbox boots with, and a listed combination is queued once its plugins are pulled. Asks are counted in the node agent's memory and start again with it.
7. **Until a combination's snapshot is held,** a Sandbox of it is restored from the template's own snapshot and the plugin pass attaches and merges every plugin of its list after the restore, which starts their services then; while the template's own snapshot is not held either, the Sandbox boots and that snapshot is queued, as ADR 0172 item 3 has it. A create of a Sandbox before its plugins' first pulls end uses the template's own snapshot.
8. **Making a combination's snapshot.** The template's Machine, once started, attaches each baked plugin's layers and has its guest merge the baked list before the readiness wait, the snapshot and the page recording of [ADR 0181](./0181-a-snapshot-carries-the-order-its-guest-first-touched-its-memory-pages-recorded-by-the-page-server-on-a-template-boots-restore-and-a-lazy-restore-resolves-those-pages-ahead-of-the-guest-amending-adr-0172-item-3.md). The node agent's record keeps the combination, each baked plugin's name, reference, blobs and layers in its slot, the size the handler's micad lists for the snapshot and when it was last used. A newer key supersedes only the older snapshots of the same template and the same combination.
9. **Restoring a combination's snapshot.** A snapshot is used only while the plugin cache holds every layer it baked; otherwise the Sandbox takes item 7's way and the node agent pulls those plugins again. The plugin cache keeps every blob a template snapshot baked, though no list names its plugin and no VM has it attached.
10. **The disk budget.** `mica-node --template-disk-budget`, a quantity (the chart's `node.templateDiskBudget`), zero or absent for none, bounds the bytes the node's template snapshots hold together, the template's own included. After each pass, while they hold more, the node agent deletes one: the one asked for least in the last day, then the one used longest ago, then the lower key; a snapshot a container waits to be restored from is kept.

## What this amends

- ADR 0180 item 6: a snapshot of a Machine that holds a layer is taken, and records the layers (item 1).
- ADR 0172 item 3: the key's plugins are the baked combination and its drivers carry the Guest Agent's digest (item 5).
- ADR 0122 item 7 is read as items 6 and 7 say: a combination neither prebaked nor asked for three times in a day is not booted but restored from the template's own snapshot with its plugins merged after, and is snapshotted at its third ask. ADR 0122 item 2's reclaim keeps a template snapshot's blobs (item 9).

## Consequences

- A Sandbox of a prebaked or frequent combination is restored with its services already running; one of a rare combination waits for its plugins' merge and services after the restore.
- Each combination's snapshot holds its own memory and root disk copy; without a budget the node keeps every combination asked for three times in a day until its template changes.
- A VM with plugins can be snapshotted, so it can sleep on the node's disk and be saved as a SandboxSnapshot; a restore needs the same layers present on the node.
- A change of the initrd, such as a new Guest Agent, makes new template snapshots.
- Asks are forgotten at a node agent restart, so a combination asked twice before it is asked from zero again.

## Signs the decision was wrong

- A rare combination's services take long enough after a restore that users wait as for a boot, and booting it with the snapshot made then is wanted instead.
- A plugin bakes correctly only after a boot-time step a merge into a running guest does not run, and starting a service is not the test of baking.
- The budget drops a template's own snapshot to keep combinations, and Sandboxes without plugins boot again; the template's own would then need its own place in the order.

## Options considered

- **A rare combination boots, and its snapshot is made at its first ask** (ADR 0122 item 7's last sentence read alone): every combination costs a boot and a snapshot on each node at its first ask, which the three asks would then never decide. Not chosen.
- **A rare combination boots each time until its third ask**: a cold boot where a restore and a merge serve. Not chosen.
- **The Guest Agent's version from a Machine's `guest_agent`**: known only after a Machine has booted, not when a key is computed. Not chosen.
