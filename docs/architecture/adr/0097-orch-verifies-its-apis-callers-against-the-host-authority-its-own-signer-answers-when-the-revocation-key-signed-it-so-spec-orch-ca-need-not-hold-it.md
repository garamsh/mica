# ADR 0097: Orch verifies its API's callers against the host authority its own signer answers when the revocation key signed it, so spec.orch.ca need not hold it

> Status: retired by PR #1250: orch was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #932, whose decision (2026-12-11) chose the second option of [#873's comment](https://github.com/garamsh/mica/issues/873#issuecomment-7619537487). It changes the rule that `spec.orch.ca` (orchd's `--ca`) is the only trust orch checks its callers against.

## Context

- **A joined host reports with a certificate of the signer's host authority.** The admission has the signer issue it ([ADR 0092](./0092-a-package-host-that-runs-no-signer-holds-no-pair-before-its-admission-and-serves-the-certificate-its-admission-had-the-signer-issue-from-the-next-handshake-on.md)), and the host presents it to `POST /v1/heartbeat` and to its renewal. Orch verified it against `--ca` and `--ca-store` alone, and `--ca-store` gains only re-signings of authorities `--ca` or `--host-ca` already hold (naru ADR 0123). Without the host authority in `spec.orch.ca`, every heartbeat was 401 and the host's LAST SEEN stayed `never`; #930 documented the step and tested the refusal.
- **Orch always runs beside a signer.** `spec.orch` needs `spec.signer`, and orch already reads its signer's `GET /v1/ca` over the signer's unix socket for the re-signings it stores.
- **The signer issues every certificate orch's callers present**, under authorities whose keys it alone holds, so trusting its host authority adds no party orch did not already rely on.
- **`GET /v1/ca` carries the revocation key's signature over the host authority** (naru ADR 0136), which every host already checks before it takes the authority for its peers. Orch holds the same public key (`--revocation-public-key`).

## Decision

**Each member reads its own signer's host authority, keeps it in `signer-host-ca.pem` beside `--renewed-cert` when the revocation key signed it, and its API verifies callers against that file beside `--ca` and `--ca-store`; `spec.orch.ca` need not hold the host authority, and one it holds is still trusted.**

1. **What is taken.** The member takes the host authority of its signer's `GET /v1/ca` only when `hostSignature` verifies with `--revocation-public-key` and the certificate is a self-signed authority (`identity.SignedHostAuthority`). It writes it alone to `/var/lib/naru/orch/renewed/signer-host-ca.pem` (0644, in one rename), in place of what the file held. The operator and orch authorities of the answer are not taken: only re-signings of ones `--ca` holds are, as before.
2. **Where it is trusted.** The API on `--listen`, which hosts call, verifies callers against `--ca`, `--ca-store` and that file, read again at a handshake when one changed (`identity.FilePool`). The Machine API, the routing push's caller trust and etcd do not read it: no host calls them. A joined host's client trust is still `spec.orch.ca` alone.
3. **When.** The member reads the signer once before its API listens, and again every minute while it runs.
4. **A signer that does not answer, or whose answer does not verify, changes nothing.** The member starts all the same and keeps the file as it stands: what an earlier read wrote, or none. Until a read succeeds, a host is verified against `--ca` and the store alone, so one whose authority only the signer offers is refused with 401, as before this decision. The failure is logged once at warning level until it changes or a read succeeds. An answer with no `hostSignature`, from a signer before naru ADR 0136, is such an answer.
5. **Rotation.** An answer that verifies replaces the file whole, whether it is a re-signing of the same key or another key: the member trusts the host authority its signer answers now, and the one before it only while `--ca` holds it. A host whose certificate the replaced authority issued is refused from the next handshake, unless `--ca` holds that authority.
6. **An authority the operator lists is unchanged.** `--ca` and `--ca-store` are read as before, so a cluster whose `spec.orch.ca` holds the host authority behaves as it did, a signer that never answers included.

## Options considered

- **Keep the operator listing it** (#873 option 1). It leaves the operator copying, by hand, an authority orch can read from the signer it runs beside, and a missed copy shows only as LAST SEEN `never`; the decision rejected it as against the convenience principle of #920.
- **Fail fast when it is missing** (#873 option 3). It reports the mistake and leaves the same manual step.
- **Take the host authority without the signature.** The socket is local and the signer's, so the answer is already the signer's. The signature costs one check, binds the file to the key orch already trusts for the revocation list, and is the check every host already makes for the same authority (naru ADR 0136), so a signer that answers anything else is not trusted silently.
- **Store it in `--ca-store`.** The store gains only re-signings of authorities already held, never a new key (naru ADR 0123), and every pool reads it, the Machine API's and the host client's among them, so their trust would widen.
- **Keep the last authority beside the new one at a rotation.** It would trust an authority the signer no longer answers, with no end chosen by anyone; an operator who needs the old one during a rotation lists it in `spec.orch.ca`.
- **Hold it in memory only.** A member restarted while its signer does not answer would refuse every host it verified before the restart.

## Consequences

- `spec.orch.ca` holds the orch and operator authorities; the host authority there is optional. It still decides what a joined host trusts as clients, so the operator authority must stay.
- A host certificate is accepted by the API from the first handshake after the member read its signer, whether or not the operator listed the authority.
- A certificate the host authority issued with another role would be read with that role, as it was when `spec.orch.ca` held the authority: orch reads the role from the certificate, not from its issuer. The signer holds that authority's key and issues only host certificates from it.
- A signer that stays down at a member's first start leaves its hosts refused until it answers, now logged at warning level, where before the decision they were refused for as long as the operator's copy was missing.

## Signs the decision was wrong

- A host is refused because the signer rotated its host authority before the host renewed under the new one, and the operator had to list the old authority to bridge it.
- A member's signer answers a host authority the other members' signers do not, and hosts are refused at one member alone.
- A role other than the host is read from a certificate the host authority issued.
