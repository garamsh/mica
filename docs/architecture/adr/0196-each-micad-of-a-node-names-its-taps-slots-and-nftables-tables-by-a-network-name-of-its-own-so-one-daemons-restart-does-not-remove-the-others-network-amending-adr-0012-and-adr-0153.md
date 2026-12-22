# ADR 0196: Each micad of a node names its taps, slots and nftables tables by a network name of its own, so one daemon's restart does not remove the other's network, amending ADR 0012 and ADR 0153

> Status: proposed
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A cluster node runs one micad per RuntimeClass handler, `mica-light` and `mica-computer`, as containers of the `mica-node` DaemonSet's Pod, both in the host's network namespace ([ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md), ADR 0126). Each takes a prefix of its own, but every micad named its Machines' taps `mcad` and 11 hexadecimal characters, its free slots `mcas` and 11 ([ADR 0153](./0153-micads-network-adapter-keeps-a-pool-of-prepared-taps-each-with-addresses-of-its-own-renamed-to-a-machines-tap-at-apply-and-back-at-withdraw-amending-adr-0011-and-adr-0012.md)), and its nftables tables `mcad` ([ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md)). At its start a micad replaces those tables whole and deletes every tap of that form its records do not keep, and its rules match every tap whose name starts `mcad`.

On garam-dev (v0.1.0-dev.12) a change of the DaemonSet's spec restarted both daemons of each node. The first to reconcile deleted the other's taps and replaced the shared tables without the other's chains; the other then found its Running Machines without a tap and Faulted them ("the Machine's network could not be restored after micad restarted"), and `mica-node` ended their sandboxes. Between restarts the shared prefix also let one daemon's rules, the private-range drops and the gateway's translation among them, act on the other's taps.

Alternatives weighed:

- **One tap prefix, with ownership read from the tap.** A Machine's tap made at Apply carries no record of whose it is; a slot's alias does, a Machine's own tap does not. Rules matching by name prefix would still reach the other daemon's taps.
- **A name per daemon, derived by micad from its socket or state directory.** Nothing an operator reads in the configuration tells which taps are whose, and a moved state directory would orphan every tap.
- **A name per daemon in its configuration** — chosen.

## Decision

1. **`network.name` is a daemon's network name**: three lowercase letters. Its Machines' taps are the name, `d` and 11 hexadecimal characters; its free slots' taps the name, `s` and 11; its two nftables tables, netdev and inet, are named as its taps start. Every rule that concerns all of its Machines matches its own tap prefix, and its start lists, keeps and deletes only taps of its own names. Two daemons of distinct names share no device, no table and no prefix a rule matches by.
2. **Empty is `mca`**, the default name: taps `mcad…`, slots `mcas…`, tables `mcad`. When this was decided the default was the name every daemon had used until then, `mvm`; [ADR 0212](./0212-the-project-is-mica-its-daemon-micad-and-its-command-mica-with-no-alias-of-an-earlier-name-and-a-node-of-v0-1-x-is-emptied-and-installed-again-amending-adr-0188-item-7.md) made it `mca`, which no release before MICA used. A node of one micad needs no name.
3. **Each daemon of a node takes a name of its own.** The chart names `mica-light`'s network `mcl` and `mica-computer`'s `mcc`.
4. **A daemon of another name takes over what it made under the default names.** At its start, before it reconciles, it renames the tap of each Machine its records hold from the default name to its own (the link down for the rename and up again; the VMM keeps its descriptor), and each free slot of the default name whose addresses are inside its prefixes. A tap it cannot tell is its own is left for the daemon whose it is. Once no tap of the default names is left on the node, it deletes the tables of the default name, whose rules then match nothing.

## What this amends

- ADR 0012's one table named `mcad` is now the table of a daemon's name, `mcad` for the default.
- ADR 0153's slots named `mcas…` are now named by the daemon's name, `mcas…` for the default.

## Consequences

- A node's daemons restart together or apart without touching each other's Machines; each one's policy, private-range drops and gateway translation act on its own taps only.
- The upgrade that first gives the daemons names keeps their running Machines: each renames its own taps. Until both daemons have run it, the tables of the default name stay, matching only taps not yet renamed.
- Two daemons of the same name on one node still remove each other's network, as before; the name is the operator's to keep distinct.

## Signs the decision was wrong

- A node runs more daemons than three-letter names are easily kept apart for.
- A tap of the default names is left on a node with no daemon of that name, and the tables of the default name are never deleted.
