# ADR 0115: hostd gives a resumed Machine the CA its gateway holds for its workspace, by writing the two files through the Guest Agent after the restore, amending ADR 0098

> Status: retired by PR #1250: mica-hostd was removed with the old cluster (garamsh/mica#1148); it was accepted
> Date: 2026-12-14

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1005, found while implementing #941.

[ADR 0098](./0098-hostd-chooses-the-address-of-a-machine-that-binds-a-secret-and-gives-it-to-the-egress-gateway-before-the-create-so-the-machine-boots-with-its-ca.md) gives a Machine that binds a secret its workspace's CA as two files at its create. A Machine resumed from a snapshot keeps those files, and hostd gives the gateway the resume's workspace. A gateway that does not hold that workspace, on another host or after the delete removed it, makes a new CA for it, which the guest does not trust. The resumed Machine then fails TLS to every host the gateway intercepts. It fails closed: nothing is forwarded and no value is exposed.

A resume has no create to carry files, and its address is chosen by micad, so ADR 0098's order does not apply. The Guest Agent can write a file into a running guest, which the Host API exposes as `PUT /v1/microvms/{name}/files`.

Candidates weighed:

- **The gateway keeps or exports a workspace's CA with its snapshot, or the CA moves with the snapshot through orch.** Both move a CA's private key between hosts, and a CA that signs for the hosts of a workspace's secrets would then live wherever a snapshot does. They also need the gateway's state kept per snapshot and deleted with it.
- **hostd writes the CA the gateway holds into the resumed guest** — chosen. Only the certificate, which the guest is given at a create already, crosses; no key moves.

## Decision

1. **After a restore on no network that has a `gateway`, hostd reads the workspace's CA from the gateway** (`GET /v1/workspaces/{id}/ca`), once the workspace is put and the Machine attached.
2. **It writes the CA into the guest only when the guest holds `/etc/mica-egress/ca.pem` and that file is not the gateway's CA.** It writes `ca.pem` as the CA alone and `ca-bundle.pem` as the CA and the host's trusted roots, both through the Guest Agent's write, as a create makes them. The variables the snapshot's environment holds name the same two paths, so the files alone change.
3. **A snapshot with no CA file, and a workspace the gateway holds no CA for, are left as they are.** The first was never given one, and the second has no secret to intercept for.
4. **A write that fails fails the resume:** the Machine is deleted as for a failed attach, its disks stay the snapshot's, and the workspace is taken off the gateway. A gateway that does not answer is 503, as for the put.

## Consequences

- A Machine resumed anywhere reaches the hosts its secrets go to with the CA its gateway signs for.
- A process of the snapshot that read its trusted roots into memory before the snapshot keeps the old CA until it reads the file again; one that reads the file for each connection, as `curl`, Python's `requests` and `git` do, or at start, as Node.js does, is right after a restart of it.
- The resume gains up to three guest calls and a read of the gateway's CA.

## Signs the decision was wrong

- Long-running processes of resumed Machines that hold the CA in memory are common, so the new CA does not reach them in time.
- A resumed Machine must not run until its CA is in place, which a write after the restore cannot promise: the guest runs between the restore and the write.
