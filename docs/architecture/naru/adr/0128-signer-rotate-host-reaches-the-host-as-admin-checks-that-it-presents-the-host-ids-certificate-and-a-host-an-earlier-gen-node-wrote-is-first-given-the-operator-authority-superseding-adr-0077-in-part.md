# ADR 0128: signer rotate-host reaches the host as --admin, checks that it presents the host ID's certificate, and a host an earlier gen node wrote is first given the operator authority, superseding ADR 0077 in part

> Status: retired by PR #1250: mica-signer was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/naru#412, as part (f3) of the work [ADR 0125](./0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md) records, at the review of garamsh/naru#482. It supersedes item 4 of [ADR 0077](./0077-the-signer-rotates-a-hosts-pair-with-the-old-serial-revoked-registers-offline-pairs-by-serial-and-hostd-refuses-a-revoked-key.md) in the host client it names. The rest of that item, one command for all four steps and the key made on the workstation, stands.

## Context

- **The host client of ADR 0077 item 4 is gone.** `naructl signer rotate-host` called the host API with `--host-client`, a client file `gen host-client` wrote under the `gen host-ca` authority. ADR 0125 item 8 removes both commands, so no person makes that file any more.
- **The signer's person is already at hand.** The command names `--admin`, whose certificate the signer's operator authority issued, and the other signer commands reach a Node's API as that person with `--host-ca` ([ADR 0126](./0126-naru-signer-init-prints-the-host-authority-a-joined-hosts-node-api-trusts-the-re-signings-hostd-keeps-and-the-signer-commands-reach-a-nodes-api-as-their-person.md) item 3). hostd takes an operator certificate the signer issued as the `provisioner` role ([ADR 0080](./0080-a-seed-joined-host-accepts-an-operator-certificate-the-signer-issued-and-takes-its-role-from-the-certificates-organizational-unit.md)).
- **Not every host trusts that authority.** A host that joined from the install seed, or whose signer issues its pair, has the operator authority in its `--client-ca`. A host an earlier `gen node` wrote has, in `/run/naru-hostd/client-ca.crt`, the `gen host-ca` authority and the one `--host-client-ca` named (orch's). Its `--client-ca-store` holds re-signings of authorities it already trusts, never a new one (ADR 0122 item 4). Such a host refuses `--admin`.
- **The host's chain does not tell one host from another.** Every host's certificate chains to the same host authority, and `--host-server-name` names what the certificate is checked against, which may be a name every host shares. The rotation sends the new private key in its PUT.

## Decision

1. **`rotate-host` reaches the host as `--admin`.** It dials `--host` (port 7443 when none is given) with `--admin`'s certificate, opened with `--passphrase-file`, and verifies the host's certificate against `--host-ca` for `--host-server-name`, or for `--host`'s address without it. `--host-client` is removed and refused as an unknown flag. The signer is reached by `--socket`, by `--config`, or through `--endpoint`'s Node API with the same `--host-ca`.
2. **The host must present the certificate of `--host-id`.** After its chain is verified, the host's certificate must have `--host-id` as its CN or as one of its DNS names, or the handshake is ended before the PUT, so the new key is never sent to another host. Every certificate the signer issues a host carries both.
3. **A host an earlier `gen node` wrote is first given the operator authority.** The operator adds the certificate `naructl signer ca` prints as the operator authority to the content of the host's `/run/naru-hostd/client-ca.crt`, keeping what it holds, by `naructl apply` of that `spec.files` entry with the host's Node API client file, or, with no Node API to reach, in the host's `user-data` and a reboot. hostd reads `--client-ca` again at the next handshake after it changes. `docs/operate/rotate-a-host.md` step 1 is the procedure.
4. **The refusal names the step.** When the host ends the handshake with an alert or answers 401 or 403, `rotate-host` says that the old pair is still valid and in use, that the host refused `--admin`'s certificate, and points to step 1 of `docs/operate/rotate-a-host.md` by its heading. It revokes nothing.

## Options considered

- **Keep a legacy `--host-client`** for hosts an earlier `gen node` wrote, beside `--admin` for the others. Rejected (the PM, at the review of garamsh/naru#482): it keeps a second host credential, made by a command that no longer exists, for the hosts the operator can give the operator authority once, and two paths to the host would each need their tests.
- **Give hostd the operator authority from orch,** through the agent's store. Rejected: the store takes re-signings of an authority the host already holds and never a new one (ADR 0122 item 4), and widening it would let orch add whom a host trusts.
- **Check the host ID by `--host-server-name` alone.** Rejected: the operator may give a name that several hosts' certificates carry, and the key would go to whichever host answers at `--host`.

## Consequences

- No person-made credential is left on the rotation's path, and the operator rotates a host with the person file that also signs the request.
- A host an earlier `gen node` wrote needs one apply before its first rotation. Orch's authority stays in the file, so orch keeps reaching the host.
- A host whose certificate names another ID is refused before the signer's new certificate is used; the signer has issued it, and the next rotation revokes it as an old serial.
- The harness's hosts trust the operator authority from the start, so the QEMU rotation tests do not run step 1. `TestSignerRotateHost_RefusedByAHostThatTrustsNoOperatorAuthorityNamesTheStepThatLetsItTakeAdmin` runs a host whose pool is the `gen host-ca` authority and orch's, refused, then with the operator authority added, rotated.

## Signs the decision was wrong

- Operators of earlier hosts cannot apply the file, for example because the host's Node API client file is lost and the host cannot be rebooted: then a transitional `--host-client` was the cheaper path after all.
- A signer-issued host certificate names its host ID neither as CN nor as a DNS name: then the check must read the ID from where the certificate carries it.
