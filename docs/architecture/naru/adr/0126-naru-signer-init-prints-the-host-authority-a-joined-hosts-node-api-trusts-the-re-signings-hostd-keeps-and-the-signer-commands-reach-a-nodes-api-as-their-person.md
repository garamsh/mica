# ADR 0126: naru-signer init prints the host authority, a joined host's Node API trusts the re-signings hostd keeps, and the signer commands reach a Node's API as their person

> Status: retired by PR #1250: mica-signer was removed with the old cluster (garamsh/mica#1148); it was accepted; items 2 and 3 superseded by [ADR 0145](./0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md)
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#412, as part (f2a) of the work [ADR 0125](./0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md) records. That ADR decides that a joined host's Node API takes the re-signings hostd keeps (item 6), and that naructl reaches the Node API with a person file (item 7). This one decides how each is built, how an operator gets the authority a control host's APIs chain to, and which names `gen node` gives a signer's own Node. It supersedes nothing.

## Context

- **The first reach of a control host.** A control host's Node API serves the certificate its signer issued (ADR 0125 item 5), so naructl dials it with the signer's host authority (`--host-ca`). `naru-signer init` printed only root's certificate and the revocation key on the console. The operator had no host authority until it could already reach the Node, and `naructl signer ca` reads the authorities through that same Node API.
- **A joined host's Node API pool was fixed.** Its `spec.api.clientCA` is the profile's `apiClientCA` and the orch authority bundle orch gave the host at admission. hostd trusts the same bundle (`/run/naru-hostd/client-ca.crt`) and the re-signings of it the agent stores from orch (`--client-ca-store`, [ADR 0122](./0122-a-host-renews-its-certificate-under-its-key-in-its-last-90-days-retires-its-others-trusts-a-re-signing-of-an-authority-it-holds-and-pins-orch-by-its-authoritys-key-superseding-adr-0041-and-0082-in-part.md)). The Node API trusted the bundle alone, so it lost a person whose authority's certificate ended, two years after hostd's pool had refreshed.
- **The signer commands already name a person.** Every one that signs a request takes `--admin` and `--passphrase-file`, and `operator renew` takes `--identity` and `--passphrase-file`. A second person flag for the transport would need a second passphrase flag, for what is the same person.
- **naru.yaml does not carry the Node's address.** The address is in the NoCloud network-config, and init takes for `spec.signer.nodeNames` only names the configuration gives the Node (ADR 0125 item 2).
- **The PM's decisions (2026-11-29).** The PM approved each recommendation below: the host authority on the console (Q-a); the store derived from `spec.host.orch` (item 6); `nodeNames` from `--address` and `--serving-address`, refused at generation when not given (Q-b); and `--host-ca` as the host commands spell it.

## Decision

1. **`naru-signer init` prints the host authority on the console**, after root's certificate and the revocation key, as a third PEM block headed `host authority:`. It is public, as the other two are. The operator saves it and passes it as `--host-ca` to every command that reaches a control host's API, from the first.
2. **A joined host's Node API trusts the re-signings hostd keeps.**
   - On a host enrolled with orch (`spec.host.orch`), init gives hostd `--client-ca-store=/var/lib/naru/hostd/client-ca.pem` (`config.HostdClientCAStore`), so the path has one source.
   - Parse sets `spec.api`'s `ClientCAStore` (not part of the stored form) to that path, unless the Node API serves the signer's pair, whose pool is the signer's.
   - Each handshake trusts `spec.api.clientCA` and the certificates of the store, read again when the file changes. Until hostd has stored a re-signing, the file is absent and `clientCA` alone is trusted. The profile's `apiClientCA` stays an extra inside `clientCA`.
3. **The signer commands reach a Node's API as their person.**
   - Beside `--socket` and `--config`, a signer command takes `--host-ca` with `--endpoint`. It then presents the certificate of the person it already names: `--admin` for a command that signs a request, `--identity` for `operator renew`. It opens that person with the command's `--passphrase-file`.
   - `signer ca` and `orch ca` sign nothing, so they take `--identity` and `--passphrase-file` for it.
   - `signer reissue-root` takes neither: its `--passphrase-file` is the recovery key's, and it runs when root's certificate is what is lost. It reaches the signer by `--socket` or `--config`.
   - `revoke-host` and `revoke-orch` take `--endpoint` once for each signer with `--host-ca`, as they do with `--config`.
   - The flag is `--host-ca`, as the host commands and the Node API commands spell it ([ADR 0080](./0080-a-seed-joined-host-accepts-an-operator-certificate-the-signer-issued-and-takes-its-role-from-the-certificates-organizational-unit.md)). ADR 0125 item 7 names it `--ca`; its Errata says so.
4. **`gen node --signer` names the Node's addresses.**
   - `spec.signer.nodeNames` is the `--address` IP and each `--serving-address`. `gen node` refuses one that is not also a `--signer-peer-name`, an `--orch-san` or the host of an orch URL, as init would.
   - On such a Node, `gen node` writes no pair for hostd and no client authority of its own, and refuses `--host-client-ca`. It needs no host authority for `--host-region`.
   - It writes a `spec.api` that names no pair, unless `--ca-dir` holds an `api/` authority, whose pair is served as before (ADR 0125 item 5).

## Options considered

- **`naructl signer ca --socket`** for the first host authority. Rejected: it needs a shell on the control host, and the console is where the operator already reads root's certificate.
- **The Node API reads hostd's `--client-ca` file and store** in place of `spec.api.clientCA`. Rejected: the profile's `apiClientCA` would need a file of its own, and the Node API would depend on a file hostd's service entry names.
- **A `spec.api.clientCAStore` field in the user-data.** Rejected: the store is hostd's, and its place follows from `spec.host.orch`, so the user-data would carry a path it cannot change.
- **A transport `--identity` on every signer command,** beside `--admin`. Rejected: one person would be named twice, with a second passphrase flag, or a shared one that two different files could not use.
- **`nodeNames` taken as the peer names and orch SANs.** Rejected (Q-b): a peer name the operator gave for the peer listener alone would reach the Node's API certificate unasked.

## Consequences

- An operator reaches a new control host's Node API with root's person file and the console's host authority, with no client file and no person-made authority. `docs/operate/first-hosts.md` loses its step 1.
- A joined host's Node API keeps its operators across a re-signing of the operator authority, as its host API does.
- The signer commands' `--endpoint` is no longer `--config`'s alone, and the refusal for a missing route names `--host-ca`.
- Restoring a blank control host's signer through its Node API does not work on the signer path: a blank signer has issued no pair, so the Node API refuses every handshake. `docs/operate/recover-the-control-plane.md` keeps `--config` until the signer restores itself from user-data, which ADR 0127 is to decide (the PM, 2026-11-29).

## Signs the decision was wrong

- Operators copy a different PEM block as the host authority, and the first dial fails: then init should write the block to a file the console names, or print its key's SHA-256 beside it.
- A joined host's operators are refused after a re-signing that hostd took: then the Node API's store is not the file hostd writes, and the path should be passed to both from one flag.
- A person reaching a signer through a Node needs a different certificate from the one that signs the request: then the transport needs a person flag of its own after all.
