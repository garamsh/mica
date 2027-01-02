# ADR 0256: A Sandbox with an engine inside carries an annotation that is never taken off, which mica-node sets before it turns on an engine plugin, and no SandboxSnapshot is taken of it, amending ADR 0169 item 3

> Status: accepted
> Date: 2026-12-31

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) item 15: a login is not taken out of the computer it was made in, so `copy` and an exported snapshot are refused for a computer of the kind *engine inside*. Nothing marks such a computer today.
- An engine gets into a workspace by a plugin of `plugins/engines/`, or in the image, which MICA does not look into. A person signs in at any time after that, in the engine's own way. The login is then in the VM's disk and memory, and stays there when the plugin is turned off.
- A `SandboxSnapshot` ([ADR 0169](./0169-a-sandboxsnapshot-is-taken-and-deleted-by-the-node-agent-that-runs-its-sandbox-held-by-a-finalizer-and-a-sandbox-annotated-with-one-of-its-own-namespace-is-restored-on-that-node.md)) has one use, a new Sandbox made from it, which is a copy. A Sandbox's own sleep, on the disk or as `Suspended`, uses other snapshots.

## Decision

1. **The mark is an annotation of the Sandbox**, `sandbox.garam.sh/engine-inside: "true"`. A caller gives it to a Sandbox whose image holds an engine, at the create or later. `mica-controller` refuses any other value.
2. **It is never taken off.** `mica-controller` refuses a change that removes it, since a login made meanwhile is still in the VM.
3. **An engine plugin says that it is one**: `engine: true` in the plugin's config, from `customizations.mica.engine` of its Feature or of one that it installs with it. The Features in `plugins/engines/` have it.
4. **`mica-node` sets the annotation before it merges such a plugin** into a VM, and does not merge it while the annotation cannot be written.
5. **No `SandboxSnapshot` is taken of a Sandbox with the mark.** It is `Ready` `False` with the reason `EngineInside`. One taken before the Sandbox had the mark stays as it is and may be used.
6. **The VM's own sleep goes on as before**, and so does a template's snapshot, which is taken of a VM that no person has used. No engine plugin is baked into one, since its Sandboxes would have the plugin before the mark.
7. An exported snapshot ([#1104](https://github.com/garamsh/mica/issues/1104)) and a `copy` of the Computer contract go by the same mark when they are built.
8. **The annotation and the reason `EngineInside` are names of the capability specification** that ADR 0194 has MICA implement, since a caller sees both. They go into it as part of the capability `snapshot`, written by the caller or by the implementation, before a release of MICA has them. The capability stays at `v1`: a caller that does not know the reason still reads that the snapshot is not `Ready`.

## Consequences

- A workspace that had an engine plugin on for a moment is not copied any more. Its work is taken out by files or by git.
- MICA does not see an engine that a user installs in a plain computer, or a login made there. A copy carries it, and [computer.md](../computer.md) says so.
- A plugin that an earlier `mica plugin build` made does not say that it is an engine, and is merged without the mark until it is built again.
- A client that writes a whole Sandbox and leaves the annotation out is refused. It keeps what others wrote, as it does for the annotations the node agent writes.
- A node of a release before this one merges an engine plugin without the mark. A snapshot taken there holds what a snapshot held until now.

## What this amends

- ADR 0169 item 3: one more reason for which no snapshot is taken.

## Alternatives rejected

- **The model route of the workspace's `EgressPolicy` as the mark.** A login of a subscription uses the vendor's own host and no route, and a plain program may have a route.
- **The plugin list alone.** It says nothing of an engine in the image, and forgets one that was turned off.
- **A refusal when a Sandbox is made from the snapshot.** The login would be in a snapshot whose only use is refused, and one that a later release exports.
- **A search of the VM for a login.** Each engine keeps its own in its own place, and a search that misses one is worse than none.

## Signs the decision was wrong

- Callers set the mark on every Sandbox, or ask how to take it off.
- Snapshots are wanted of a computer with an engine inside for its own later use, and are not a copy.
