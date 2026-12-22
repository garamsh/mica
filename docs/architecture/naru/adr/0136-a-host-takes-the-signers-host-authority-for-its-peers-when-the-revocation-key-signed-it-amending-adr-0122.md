# ADR 0136: a host takes the signer's host authority for its peers when the revocation key signed it, amending ADR 0122

> Status: retired by PR #1250: mica-hostd and the signer were removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-06

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#507. It amends [ADR 0122](./0122-a-host-renews-its-certificate-under-its-key-in-its-last-90-days-retires-its-others-trusts-a-re-signing-of-an-authority-it-holds-and-pins-orch-by-its-authoritys-key-superseding-adr-0041-and-0082-in-part.md): a host still takes no other new authority from orch.

## Context

- Hosts are clients of each other's host API when a Machine's volumes are copied, presenting the pair the signer's host authority issued, and verify each other against their own client authorities.
- A host an earlier `gen node` wrote trusts the offline host authority and orch's in `--client-ca`. An operator appended the signer's host authority by hand before a rotation.
- A host whose signer issues its pair has the operator and orch authorities in `--client-ca` (`signer/node/client-ca.crt`), so it takes no peer's pair.
- The signer initialised a host authority with the name `gen host-ca` gave its own, `CN=naru-host-ca`.
- ADR 0122 lets a host take only re-signings of authorities it holds from orch, so orch alone cannot add one.

## Decision

1. `GET /v1/ca` carries `hostSignature`: the revocation key's Ed25519 signature over `naru-host-authority\n` followed by the host authority's DER.
2. The host's agent, given `--revocation-public-key`, stores a host authority whose signature verifies and that is a self-signed authority in `peer-ca.pem` beside `--client-ca-store`. The host API verifies clients and peers against it too, and the agent checks a renewed certificate against it.
3. The Node API does not read that file.
4. A check that fails runs again after a minute, not a day.
5. A signer initialised from now on names its host authority `naru-signer-host-ca`. A signer already initialised keeps its authority.

## Options considered

- **Append the authority in `rotate-host`.** Rejected: it changes a host's configuration through the Node API, which a person must reach, and does nothing for a signer host or a host that is not rotated.
- **Write it into `signer/node/client-ca.crt`.** Rejected: the Node API verifies people against that file, and the other hosts that need the authority run no signer.
- **Store it in `--client-ca-store`.** Rejected: a joined host's Node API reads that store ([ADR 0126](./0126-naru-signer-init-prints-the-host-authority-a-joined-hosts-node-api-trusts-the-re-signings-hostd-keeps-and-the-signer-commands-reach-a-nodes-api-as-their-person.md)), so its trust would widen.
- **Take it unsigned from orch's pinned connection.** Rejected: orch could then make any authority one the hosts trust.

## Consequences

- The revocation key now vouches for an authority. Its holder is the signer, which holds every authority's key, so it gains nothing.
- A host with no `spec.host.revocationPublicKey` takes no authority until a merge patch gives it the key (`naructl apply --mode reboot`), which works on a running host, a signer host included, because it touches no file the Node API reads. A host without `spec.host.orch` runs no agent and is no peer orch lists, so no volume is copied to or from it.
- Orch drops a field it does not know, so orch and the signer are upgraded before the hosts take it.
- A rotation moves the host API to the new pair. The Node API of a host that serves its offline pair there keeps it.

## Signs the decision was wrong

- A volume copy fails a handshake between hosts that both run this release.
- A second authority needs the same signature: then the signature should cover a list.
