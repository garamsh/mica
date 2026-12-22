# ADR 0089: mica setup single-host sets a host up as a single host in one run that is safe to repeat, keeps root's person file on the host, and tells no KVM and another unmet condition apart

> Status: retired by PR #1250: single-host mode was removed with mica-hostd (garamsh/mica#1148); it was accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #955. It settles the set-up that the Consequences of [naru ADR 0146](../naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md) leave to how a package host turns single-host mode on, for the host garam turns micad on at.

## Context

- **garam turns micad on once.** At its first run garam asks for administrator rights once, and goes on without micad where the user refuses or the host has no KVM (garamsh/discussions Discussion #9, comment of 2026-12-11T15:15:28Z, item 1). garam is a program: it needs one command, a result it can read, and a way to tell "this host can never run micad" from "the set-up broke".
- **The set-up was the operator's by hand.** naru ADR 0146 puts a single host's Machine API in `mica-hostd`, its callers' certificates with the signer on the host, and says the set-up is a signer init, a caller token and hostd's flags. On a package host that is: a recovery key (`mica orch init`), root's key and request (`mica operator request`), `mica-signer init` as the signer's user, root's person file (`mica operator person`), the signer's and hostd's flags in `/etc/mica/*.env`, micad's template, the units, and a caller's certificate (`mica caller credential`) ([first-hosts.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/operations/naru/first-hosts.md), [install.md](../../operations/install.md)).
- **Root's person file is behind every caller certificate.** The signer issues a caller's certificate for a request root signs, or for a one-time token root asked it for ([naru ADR 0116](../naru/adr/0116-a-caller-registers-once-with-a-one-time-token-root-asks-the-signer-for-and-a-key-it-makes-where-it-runs-and-renews-its-own-certificate-superseding-adr-0108-item-4s-issuance.md)). A set-up that is run again to give the caller a new certificate needs root's person file and its passphrase where it runs, either way.
- **What a single host serves.** hostd in single-host mode needs a serving pair and the authorities of its clients: the signer issues the host its own pair and writes the pool of the APIs' clients, the operator and orch authorities, when it is started with `--node-id` ([naru ADR 0125](../naru/adr/0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md)), which hostd serves with `--signer-pair`. It reads the revocation list from the signer's socket and needs the revocation key's public half that `mica-signer init` writes. Its Machines admit the template's IPv4 gateway (ADR 0082).
- **A desktop has one user.** The Machine API on all addresses, the default `0.0.0.0:7600`, would put a desktop's Machines' API on its network.
- **The host conditions are checked by code already.** `mica host check` reads them (naru ADR 0143, ADR 0087), and `mica host image-cache` meets the image cache's on a file system without fs-verity (ADR 0087 item 1).

## Decision

**`mica setup single-host --user <login> [--caller garam]`, run as root on a host with the packages, checks the host's conditions and changes nothing on a host that misses one; otherwise it does each step of a single host's set-up that is not done yet, issues the caller a certificate it gives to `<login>`, waits until the Machine API answers that caller, and reports how it ended as one line of JSON and an exit code.**

1. **Conditions first.** It reads the conditions `mica host check` reads. Where `/dev/kvm` is unmet it ends with the state `no-kvm` and exit code 3; where another is unmet, `host-unfit` and exit code 4; each with every unmet condition and what meets it. In both it has changed nothing. Where the image cache's is the one unmet, it does what `mica host image-cache` does and checks again.
2. **The packaged files.** It ends with an error where the files of `micad`, `mica-guest`, `mica-hostd`, `mica-signer` or `mica-egress` it needs are missing, naming the package.
3. **Files it writes.** micad's template is written once, from the one the micad package ships, and a template that is there is kept, since it is the operator's to edit (install.md step 4). `/etc/mica/mica-signer.env`, `/etc/mica/mica-hostd.env` and the drop-in `/etc/systemd/system/mica-hostd.service.d/single-host.conf`, which orders hostd after the signer, open with a line that names this ADR: such a file is replaced when it differs, and a file without that line is not setup's, so setup ends with an error that names it before it makes anything.
4. **Root on the host.** The first run makes, in `/var/lib/naru/single-host` (0700, root's): a random passphrase, the recovery key encrypted under it and its public half, root's key and request; runs `mica-signer init` as the signer's user through a directory of that user's; and writes root's person file under the passphrase and the signer's revocation key, then removes root's plain key. A run that stopped between `mica-signer init` and the person file is finished by the next, which takes the certificate the signer kept. A signer that holds authorities while `/var/lib/naru/single-host` holds no root key or person file was made by someone else, and setup ends with an error rather than take it over.
5. **The units.** The signer runs with `--node-id=localhost --node-name=127.0.0.1`, so its host certificate names localhost and 127.0.0.1. hostd runs with that pair, the host API on `127.0.0.1:7443`, the revocation list from the signer's socket, `--machine-zone=garam.run` ([naru ADR 0120](../naru/adr/0120-a-machines-stable-name-is-one-m-label-under-the-shared-garam-run-zone-and-naru-takes-no-alias-in-the-zone-superseding-adr-0112-items-1-and-3-in-part.md)), the Machine API on `127.0.0.1:7600`, and `--machine-gateway` the template's `network.ipv4_gateway`. It enables and starts `mica-signer.service`, waits until the signer answers and has written the host's pair, then enables and starts `micad.service`, `mica-egress.service` and `mica-hostd.service`. A unit whose file it wrote is restarted.
6. **The caller.** `/var/lib/naru/callers/<caller>/` holds `tls.crt`, `tls.key` (0600) and `ca.crt`, the signer's host authority, which the Machine API's certificate chains to; the directory is 0700 and its files `<login>`'s. A certificate is issued, for the most days the signer gives (90), where there is none, where it is not the signer's operator authority's for that name and key, or where it ends within 30 days; otherwise it is kept. It is ready once the Machine API lists the caller's Machines with it.
7. **What garam reads.** Standard output is one line of JSON: `{"state":"ready","machineApi":"https://127.0.0.1:7600","zone":"garam.run","caller":...,"certificate":...,"key":...,"ca":...,"notAfter":...}`, `{"state":"no-kvm"|"host-unfit","missing":[{"condition":...,"missing":...}]}`, or `{"state":"failed","error":...}` with exit code 1. Standard error carries a line per step. A command line it cannot parse exits 1 with no JSON.

## Options considered

- **Keep no root on the host.** Make root's person file, issue the caller's certificate, and discard root. The host would then be unable to issue the caller a certificate again, or revoke one, without a new signer and new Machines' trust; a run again would not be safe.
- **Keep root's person file elsewhere, as a fleet's operator does.** A desktop has no other place garam controls, and garam's user is not an operator who keeps files apart.
- **A caller token and a registration by garam** (naru ADR 0116). garam would make its own key and register over the Machine API, which keeps the key from ever passing through a root process; but garam then needs the server's authority and a token handed over through the same root run, so the run is no simpler, and renewing over the API is open to garam either way.
- **A command that sets up and starts nothing, leaving the units to the operator.** garam would need to know the units and their order; the point of one command is that it does not.

## Consequences

- A desktop's root identity is as safe as root's files on that host: the passphrase sits beside the person file and the recovery key it encrypts, so the encryption adds nothing against root, and anyone who is root on the host can act as root of its signer. That is the trust a single host has anyway, since root on the host can read the signer's directory.
- The Machine API and the host API answer on the host's loopback alone; reaching a single host's Machines' services from elsewhere needs `mica-proxy`, which setup does not install or start.
- garam renews its certificate over the Machine API, or runs setup again within its last 30 days.
- micad starts only once its template names a VMM it can run: with the template the micad package ships, that is the VMM package of #956.
- An operator who set a host up by hand is refused rather than overwritten; such a host is not one setup takes over.

## Signs the decision was wrong

- garam's users decline the administrator prompt at the first run because the set-up does more than they expect, and a set-up with fewer steps, or none as root, is asked for.
- Someone who is not root on a desktop reads root's person file or the caller's key, for example through a backup of `/var/lib/naru`.
- garam needs the Machine API from another host, such as a phone on the same network, and the loopback address is in the way.
- Hosts set up by hand and then by setup, or the other way, are common, and the refusal of files setup did not write blocks more set-ups than it protects.

## Errata

- 2026-12-13: items 3 and 5 leave out the host file. hostd reads its labels from the file `--host-file` names, and without one the reconciler stopped at "read the host: host API 500" on every pass, so a single host set up by them never ran a Machine ([#1038](https://github.com/garamsh/mica/issues/1038)). Setup writes `/etc/mica/hostd/host.json` as `{"labels":{}}` once and keeps a host file that is there, as it keeps micad's template, and hostd runs with `--host-file=/etc/mica/hostd/host.json`. The decision stands.
