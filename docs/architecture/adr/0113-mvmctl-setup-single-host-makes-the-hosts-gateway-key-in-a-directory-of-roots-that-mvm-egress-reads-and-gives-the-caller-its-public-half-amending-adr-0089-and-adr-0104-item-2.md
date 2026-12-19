# ADR 0113: mvmctl setup single-host makes the host's gateway key, in a directory of root's that mvm-egress reads, and gives the caller its public half, amending ADR 0089 and ADR 0104 item 2

> Status: retired by PR #1250: single-host mode was removed with mvm-hostd (garamsh/mvmd#1148); it was accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mvmd#1059. It adds a step to [ADR 0089](./0089-mvmctl-setup-single-host-sets-a-host-up-as-a-single-host-in-one-run-that-is-safe-to-repeat-keeps-roots-person-file-on-the-host-and-tells-no-kvm-and-another-unmet-condition-apart.md) and [ADR 0108](./0108-mvmctl-setup-single-host-also-runs-mvm-proxy-on-the-hosts-loopback-with-a-zone-certificate-from-an-authority-of-its-own-and-hostd-makes-every-service-its-callers-alone-amending-adr-0089-items-2-to-7.md), and amends item 2 of [ADR 0104](./0104-a-secret-reaches-the-egress-gateway-sealed-with-hpke-to-a-cluster-gateway-key-bound-to-every-field-but-its-value-and-only-mvm-egress-opens-it-amending-adr-0081-item-6.md), whose bodies are not edited.

## Context

- **A single host set up by ADR 0089 takes no secret.** Spec release 7 takes a secret only sealed to a gateway key the server lists (ADR 0104 item 4). On a single host the listed keys are those of the private keys the host's mvm-egress holds, and placing one was the operator's step (ADR 0104 item 2). Setup placed none, so `GET .../gateway-keys` answered none and every `PUT .../secrets/{name}` was refused: garam's desktop, which runs setup once through pkexec, could put no secret (garamsh/garam#2795).
- **A caller seals to the key it was configured with.** ADR 0104 item 2 has a caller seal to the ID it was configured with, not to whatever the API lists, so that the party that answers the list is not the one that chooses the key. On a single host, root runs setup, and setup is what configures the caller.
- **mvm-egress's state directory is its own.** `/var/lib/mvm-egress` is the unit's state directory, mode 0700, owned by `mvm-egress`. A root process that writes and changes the owner of a file there acts in a directory whose entries `mvm-egress` can swap, for a link among them, between the write and the change.

## Decision

**Setup makes one gateway key of its own where there is none, in `/etc/mvmd/egress-keys`, a directory of root's that mvm-egress reads by its `--keys` flag, and writes the key's public half to the caller's directory, naming that file in its answer; the caller seals to that key.**

1. **The key directory.** Setup makes `/etc/mvmd/egress-keys`, owned by root in `mvm-egress`'s group, mode 0750, so mvm-egress reads it and can change none of its entries. It writes `/etc/mvmd/mvm-egress.env`, opening with ADR 0089's line and replaced and refused as the other units' files are, with `MVM_EGRESS_ARGS=--keys=/etc/mvmd/egress-keys`, and restarts mvm-egress where it wrote it.
2. **The key.** `/etc/mvmd/egress-keys/single-host.pem` is an X25519 private key in PKCS #8 PEM, mode 0600, owned by `mvm-egress`, as mvm-egress takes a key file (ADR 0104 item 3). Setup makes it where the file is missing, and restarts mvm-egress, so the Machine API lists it at once. It keeps one that is a regular file holding such a key, and sets its mode and owner again. A file of that name that is a link, not a regular file, or no such key is not setup's: setup ends with an error that names it before it makes anything.
3. **The caller's file.** Setup writes the key's public half, PEM as `openssl pkey -pubout` writes it, to `/var/lib/mvmctl/callers/<caller>/gateway-key.pem`, mode 0644, given to `--user` with the rest of the directory. The private key is in no other file, no log line and no answer; the log names the key's ID.
4. **What setup waits for.** Once the Machine API answers the caller, setup waits until `GET .../gateway-keys` lists the caller's key, with the same ID and the same 32 bytes, before it waits for the proxy.
5. **What garam reads.** The `ready` line also carries `"gatewayKey"`, the path of `gateway-key.pem`. The caller seals each secret to the key in that file, and only where the Machine API lists a key of that ID whose public key is that file's.
6. **Other keys** (amends ADR 0104 item 2). On a single host set up by setup, the operator's keys go in `/etc/mvmd/egress-keys` too, one file each; setup leaves every file but `single-host.pem` alone. A key the operator placed in `/var/lib/mvm-egress/keys` is no longer read there.
7. **A rotation.** The operator renames `single-host.pem` to another name in the directory, which mvm-egress goes on reading, and runs setup again, which makes a new key and gives the caller its public half; once the caller has sealed every secret again, the operator removes the old file.

## Options considered

- **The key in `/var/lib/mvm-egress/keys`, mvm-egress's default.** It needs no flag, but root would write a file and change its owner in a directory `mvm-egress` owns, where a link put in between the two would have root give `mvm-egress` a file of root's choosing outside it.
- **Setup reports the key's ID alone, and the caller seals to the key the API lists under it.** The caller still trusts a public key the API answers; the ID binds it, but the caller needs the file's bytes to check that binding anyway, and with the file a caller can seal while the API is not yet answering.
- **The caller trusts every key the Machine API lists.** On a single host the Machine API is hostd, which cannot open a value and, by ADR 0104, should not choose the key that can.
- **A key made by mvm-egress itself at its first start.** The caller would learn its key from the API alone, as above, and mvm-egress would gain a write it does not have.
- **A `--gateway-key` flag that takes the operator's key.** The desktop's setup has no operator to make one; an operator who wants another key places it in the directory as item 6 has it.

## Consequences

- A host set up by setup takes sealed secrets from its first run; a host set up before this ADR takes them once setup runs again, and a caller that read an answer without `gatewayKey` has no key to seal to until then.
- Root on the host and the `mvm-egress` user can open every value sealed to the key, as on any gateway host (ADR 0104, Consequences).
- `/etc/mvmd/egress-keys` holds a private key: keep `/etc/mvmd` out of backups that others can read, as for `/etc/mvmd/proxy/zone.key`.
- A host that ran setup and whose operator wrote `/etc/mvmd/mvm-egress.env` by hand ends setup with an error until the file is moved away, as for the other units' files.

## Signs the decision was wrong

- mvm-egress refuses `single-host.pem` on some host because of its owner or mode, and setup ends waiting for the key to be listed.
- Callers seal to `gateway-key.pem` after a rotation that did not run setup, and their secrets lack on the gateway.
- An operator's tooling expects the keys in `/var/lib/mvm-egress/keys` on a single host.
