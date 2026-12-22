# ADR 0127: a blank signer restores itself at its start from spec.signer.restore, for root's offline request bound to the bundle, the host and a day, superseding ADR 0040 in part

> Status: retired by PR #1250: mica-signer was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#412, as part (f2b) of the work [ADR 0125](./0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md) records. [ADR 0126](./0126-naru-signer-init-prints-the-host-authority-a-joined-hosts-node-api-trusts-the-re-signings-hostd-keeps-and-the-signer-commands-reach-a-nodes-api-as-their-person.md) left the restore of a blank control host's signer to this one. It supersedes [ADR 0040](./0040-naru-signer-alone-holds-the-authority-keys-in-a-private-directory-and-issues-certificates-over-a-unix-socket-against-signed-requests-and-a-recovery-key-opens-the-bundle-that-restores-them.md) item 9, and item 4 where it lists `POST /v1/restore`.

## Context

- **A blank signer cannot be reached through its Node.** On the signer path a control host's Node API serves the certificate its own signer issued (ADR 0125 item 5). A blank signer has issued none, so the Node API refuses every handshake, and `naructl signer restore --host-ca --endpoint` never reaches `POST /v1/restore` (ADR 0126, Consequences). What is left is `--socket`, which needs a shell on the host, and `--config`, whose client file is the person-made authority that ADR 0125 removes.
- **The user-data already carries the recovery files.** `docs/operate/recover-the-control-plane.md` step 2 places the recovery key and its passphrase on the first host as `spec.files` owned by the signer's user, and names that risk. The restore reads them on the host by path.
- **Root's restore request bound only the bundle.** It named the bundle's SHA-256 and expired two minutes after naructl signed it. A request that rides in user-data is signed before the host boots, and is readable on the host until the user-data is replaced.
- **The PM's decision (2026-11-29).** The signer restores itself at start from user-data, under this ADR, in (f2b) beside the fleet restore test. Root's offline-signed restore request must be bound to the bundle's SHA-256, to the target host ID, to a short expiry of 24 hours at most, and to single use, recorded so it cannot replay. A request that fails any check restores nothing and logs why. Trust on first use is rejected.
- **A nonce in the bundle cannot guard a replay.** The request is bound to a bundle that predates it, so that bundle's revocation list never holds the request's nonce. A replay of the same request and bundle into another blank signer of that host ID passes every check. The review of garamsh/naru#467 found this.
- **The PM's decision on that review (2026-11-29).** The restore is guaranteed once per blank directory, not once. The replay bound is the request's life and the prompt removal of `spec.signer.restore`. The restore's trust rests on control of the user-data, and whoever writes it already holds the recovery key.

## Decision

1. **`spec.signer.restore` restores a blank signer before it serves.**
   - The section holds the sealed bundle as base64 text (`bundle`), root's signed request (`authorisation`), and the absolute paths on the Node of the recovery key file (`recoveryKey`) and of its passphrase file (`passphraseFile`). It excludes `bootstrap` and `replica`.
   - init writes the bundle and the request under `/run/naru-signer` and runs `naru-signer restore --host-id=<metadata.name>` as a setup step of the signer's service, while the directory has no `recovery-public.json`, as it runs `init` and `join`. `serve` then starts with every listener.
   - `gen node` writes the section from `--signer-restore-bundle`, `--signer-restore-authorisation`, `--signer-restore-recovery-key` and `--signer-restore-passphrase-file`, all four or none.
2. **Root's restore request is bound to the bundle, the host and a day.**
   - The body names the bundle's SHA-256, the host ID, a nonce of 16 random bytes in hex, and `notBefore`, the time root signed it.
   - The signer refuses a request that root did not sign under the bundle's own authorities, as before. It also refuses:
     - one that names another bundle, even one of the same authorities taken later, or another host ID than the one init gives it;
     - one that has expired;
     - one with no `notBefore`, or whose `notBefore` is more than 5 minutes ahead of the signer's clock (`identity.MaxRestoreSkew`);
     - one whose expiry is more than 24 hours after its `notBefore` (`identity.MaxRestoreTTL`), whatever the signer's clock says;
     - one without a nonce of the usual length.
   - **Once per blank directory.** A restore fills a blank directory, and a directory that holds authorities is not restored over. The same request and bundle restore another blank signer of that host ID until the request expires, or until `spec.signer.restore` is removed: `docs/operate/recover-the-control-plane.md` step 4 removes it once the signer is restored.
   - **The recorded nonce.** A restore signs the request's nonce into the restored authorities' revocation list until the request expires. That is the list the signer keeps spent nonces in ([ADR 0052](./0052-a-reissue-nonce-is-signed-into-the-revocation-list-so-orchs-sync-carries-it-to-every-signer-and-a-peered-signer-refuses-a-reissue-until-it-has-taken-the-list-lately.md)), and orch's sync carries it to every other signer. It is a record for the signer's peers, not a replay guard. The signer refuses a request whose nonce the bundle's list already records, which happens only when root signs one nonce for two bundles.
   - **Trust.** The restore's trust rests on control of the user-data, and whoever writes it already holds the recovery key.
   - `naructl signer restore` signs the request offline, with `notBefore` set to its clock: `--bundle`, `--host-id`, `--ttl` (one hour by default, refused above 23 hours) and `--out`. It reaches no signer.
3. **A refused restore restores nothing and says why.** Every check runs before the signer writes. `naru-signer restore` exits non-zero with `restored nothing:` and the reason, which the console and the service's log show, and the directory stays blank. A successful one logs the bundle's SHA-256, the host ID and the nonce.
4. **`POST /v1/restore` is gone.** A restore runs only at start from the user-data, the one place the host ID comes from init, so there is one request form and one path. A blank signer serves its socket alone, which answers every call that it holds no authorities, and no longer waits to be filled while serving.

## Options considered

- **Trust on first use**: the blank signer takes the first bundle it is given. Rejected by the PM: whoever reaches the host first chooses its authorities.
- **Keep `POST /v1/restore` beside the start path.** Rejected: the socket path has no host ID unless the signer is given one, and two paths need two forms of the request.
- **A restored list in the signer's directory.** Rejected: the directory is what the loss blanks, so a list there is empty exactly when a replay could happen. The revocation list leaves the host through orch's sync.
- **A replay guard in the restore itself**, such as a record outside the signer's directory, or a request that names something only the blank directory holds. Rejected by the PM: the bundle-carried nonce cannot be that guard, and the bound is the request's life and the removal of `spec.signer.restore`, since whoever can replay the request already holds the user-data and the recovery key in it.
- **Carry the recovery key and its passphrase in `spec.signer.restore`.** Rejected: init would write secrets that `GET /v1/config` would then have to redact; the runbook's `spec.files` already places them, owned by the signer's user.
- **Count the 24 hours from the signer's clock.** Rejected: a signer whose clock runs behind would take a request for longer than a day. The day is counted from `notBefore`, which root signs. A `notBefore` up to 5 minutes ahead of the signer's clock is taken, so a small skew does not refuse a fresh request. naructl stops at 23 hours, an hour under the bound.

## Consequences

- A blank control host's signer is restored by booting it with the bundle and root's request in its user-data. No person reaches its Node first, so `docs/operate/recover-the-control-plane.md` step 3 becomes part of step 2.
- **Replay.** Until the request expires or `spec.signer.restore` is removed, a blank signer of that host ID restores from the same request and bundle: a second loss of the host, or another machine given the same user-data. It restores the authorities root sealed, which whoever holds the user-data could open with the recovery key in it anyway. The bound is the request's life (one hour by default, 23 at most from naructl) and step 4 of the runbook, whose user-data leaves the restore section out, as it leaves out the recovery files.
- A request older than its `--ttl` is refused at boot, and root signs another. The fleet test signs it just before the boot.
- `tooling/qemu`'s fleet restore test boots the first control host with `spec.signer.restore` in place of calling `naructl signer restore --config`.

## Signs the decision was wrong

- Boots fail on skew beyond 5 minutes: then `identity.MaxRestoreSkew` needs widening, or the hosts' clocks need setting before the signer starts.
- A replay within a request's life is met in practice, or the user-data is held by someone who does not hold the recovery key: then the restore needs a guard of its own, kept outside the signer's directory.
- A deployment needs to restore a signer whose host it cannot reboot: then a restore through the socket is needed again, with the host ID given to `serve`.
