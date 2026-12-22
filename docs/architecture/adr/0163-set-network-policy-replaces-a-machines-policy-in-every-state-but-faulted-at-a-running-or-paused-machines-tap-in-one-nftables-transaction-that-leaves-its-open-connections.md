# ADR 0163: Set network policy replaces a Machine's policy in every state but Faulted, at a Running or Paused Machine's tap in one nftables transaction that leaves its open connections

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

A Machine's network policy was fixed for its life ([ADR 0013](./0013-a-network-policy-is-an-allow-list-of-address-protocol-and-port-rules.md)); runtime-api.md named an operation that replaces it as an addition that keeps the version (RA-86), and garamsh/mica#832 asks for it. A client that changes what a workload may reach otherwise stops, deletes and recreates the Machine, losing its guest. micad enforces a policy at the Machine's tap ([ADR 0012](./0012-nftables-on-the-host-enforces-each-machines-policy-at-its-tap.md)): an egress and an ingress chain per tap hold the policy's rules, and the base chains jump to them.

Alternatives:

- **A patch of rules (add, remove)** — rejected. The policy is order-free (RA-74) and small; a whole policy is what Create takes, needs no rule identity, and makes the call state-targeting, so a retry is always safe.
- **Rebuild the tap's whole rule set, as Apply does** — rejected. It removes and recreates the tap's jumps and its anti-spoofing chain, and a failure between the two steps leaves the tap open or closed in a state no record describes.
- **Cut the connections the old policy opened** by removing their connection tracking — rejected for now. Removing a masqueraded connection's tracking breaks it whether or not the new policy allows it, since its replies no longer find their way back.

## Decision

1. **`SetNetworkPolicy` takes a Machine identifier and a whole policy** (release 3 of `v1alpha2`, RA-163). It is valid as at Create (RA-77) or rejected as invalid. It names a target state: a policy equal to the one in effect succeeds and changes nothing.
2. **Every state but Faulted takes it.** A Created or Stopped Machine's record takes it, and the next Start applies it. A Running or Paused Machine's tap takes it first, then the record. A Faulted Machine is precondition failed, as for the other calls that change a Machine (RA-26).
3. **The tap takes it in one nftables transaction** that flushes the Machine's egress and ingress chains and adds the new policy's rules, so a packet meets the old policy or the new one, never neither, and a failed commit leaves the old one. The tap, its anti-spoofing rules, the jumps and the addresses are not touched.
4. **A failure leaves the policy in effect.** A record that cannot be written puts the old policy back at the tap; a tap that cannot take it back leaves the Machine Faulted, since what it enforces is then unknown.
5. **Connections already open keep passing**, as replies of an accepted packet do (RA-75); only new connections meet the new policy. A client that must cut them stops the Machine.
6. **The policy is the Machine's from then on** (RA-164): Inspect and List report it, a restart of the daemon restores it at the tap from the record, a snapshot carries none (RA-85), and the creating request is not changed, so its repeat is still compared with what it asked.

## Consequences

- runtimeapitest's `NetworkPolicy` scenario checks the call in each state it can reach over gRPC, and `runtimeapifake` serves it.
- The network adapter's port gains `Replace`, called only while the tap exists.
- Narrowing a policy does not end a long-lived connection, which a client must know when it uses the call to cut access.

## Signs the decision was wrong

- Clients use the call to revoke access and are surprised that open connections survive, or ask for a flag to cut them.
- A replaced policy and a tap's enforcement disagree after a crash between the tap's commit and the record's write, which the restart's reconciliation should have settled.
