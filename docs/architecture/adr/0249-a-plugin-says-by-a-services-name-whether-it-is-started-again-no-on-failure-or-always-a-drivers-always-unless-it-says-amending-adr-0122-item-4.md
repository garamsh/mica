# ADR 0249: A plugin says by a service's name whether it is started again, no, on-failure or always, a driver's always unless it says, amending ADR 0122 item 4

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The Guest Agent starts a plugin's services while the plugin is merged ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 4), and one that ended stayed ended. The driver of a device, or the screen it drives, was then gone until the plugin was turned off and on.
- A host sees that a driver ended, as its connections close. It does not see that the screen under it ended, which is a service no host connects to.
- The config's `services` is a list of command lines. A node of an earlier release does not read a config whose `services` holds anything else, and passes over a field it does not know.

## Decision

1. **The Guest Agent starts a service again**, not the node: also while `mica-node` restarts, and also a service nothing outside the guest sees.
2. **The policy is Docker's, by its names**: `no`, `on-failure` and `always`. A service that was told to stop is not started again under any.
3. **It is a field of its own in the config, `restart`**, an object from a service's name to its policy. A Feature gives it as `customizations.mica.restart`.
4. **Without an entry a driver's service is `always` and any other is `no`.** An entry is followed for a driver too.
5. **`mica plugin build` refuses a name that is not among the services, and a policy that is not known.** A node takes a policy it does not know as `no`, and the plugin's status says so. A policy is always a string: a node cannot read a config that gives anything else, and refuses the plugin.
6. **The waits are the Guest Agent's own**, and no setting: a caller could only make them worse for its own guest.

## What this amends

- ADR 0122 item 4: a plugin's service may be started again when it ends.

## Consequences

- A plugin that is published already does what it did, but for one that declares drivers, whose programs are now started again.
- On a node or a guest of an earlier release every service starts once, as before.
- A program that ends at once under `always` is started for ever, at the longest wait.

## Alternatives rejected

- **The node starts it again.** It would stay ended while no node agent runs, and the node does not learn that a screen ended.
- **An object for each service in `services`.** A node of an earlier release would refuse the whole plugin.
- **`always` for every service.** A plugin published already may have a service that does its work once and ends.
- **A loop in the plugin's scripts.** Each plugin would write the waits again, and a stop would have to reach through the loop.

## Signs the decision was wrong

- Plugins carry loops of their own beside the field.
- Every plugin sets `always` for all its services.
