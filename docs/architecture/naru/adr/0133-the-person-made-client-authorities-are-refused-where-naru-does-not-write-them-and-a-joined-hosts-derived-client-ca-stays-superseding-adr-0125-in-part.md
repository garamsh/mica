# ADR 0133: the person-made client authorities are refused where naru does not write them, and a joined host's derived client CA stays, superseding ADR 0125 in part

> Status: retired by PR #1355: the Node API and init were removed
> Date: 2026-12-05

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#462. It supersedes [ADR 0125](./0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md) in part: item 5's pair that `spec.api` names and its extra `spec.api.clientCA`, and item 8's refusal of every `spec.api.clientCA`.

## Context

- ADR 0125 kept `spec.api.clientCA` and the profile's `apiClientCA` as optional extras and refused both from `v0.1.0-rc.1`.
- A joined host's `spec.api.clientCA` is not an extra. Orch writes it from the authorities its callers chain to, and with the re-signings hostd keeps it is the only trust that host's Node API has ([ADR 0100](./0100-a-nodes-api-takes-a-signer-issued-certificates-role-from-its-unit-through-the-table-the-host-api-reads-and-a-joined-hosts-client-ca-holds-orchs-callers-authorities-beside-the-profiles-amending-adr-0080.md), [ADR 0126](./0126-naru-signer-init-prints-the-host-authority-a-joined-hosts-node-api-trusts-the-re-signings-hostd-keeps-and-the-signer-commands-reach-a-nodes-api-as-their-person.md) item 2). Refusing the field would stop every joined host's Node API, and the stored configurations of hosts already admitted.

## Decision

The PM, 2026-12-05:

1. **The profile's `apiClientCA` is refused.** Orch writes a joined host's `spec.api.clientCA` from its callers' authorities alone. The refusal is made where a profile is written and where a joined host is admitted; a profile orch already stores is read with the field ignored, which orch logs once.
2. **A Node with `spec.signer.nodeNames` takes no `spec.api.clientCA`, and no pair.** Its Node API serves the pair and trusts the pool its signer issues. `certificate`, `key` and `keyFile` are refused with `clientCA`, because a pair is served only with a `clientCA`.
3. **Elsewhere the field stays.** On a joined host naru writes it, and a person does not set it by hand. A Node with no signer's pair that names its own pair still names its `clientCA`.

## Options considered

- **Refuse the field everywhere,** a joined host's Node API reading hostd's client authority file and its store instead. Deferred past `v0.1.0-rc.1`: every joined host would have to be admitted again at the upgrade.
- **Ignore the field in a joined host's stored configuration at boot** and refuse it on apply. Rejected: a field silently ignored says the host trusts what it does not.

## Consequences

A Node that runs a signer with `nodeNames` and holds `spec.api.clientCA`, or a pair, is refused until they are removed. A profile that holds `apiClientCA` is not stored. One orch already stores keeps serving what reads it, the field ignored, and no joined host is admitted from it until it is set again without it. A host already admitted with an `apiClientCA` keeps trusting it until its configuration is changed.

## Signs the decision was wrong

Someone needs a client of another authority on a Node with the signer's pair. Hosts admitted with an `apiClientCA` are found still trusting it long after.
