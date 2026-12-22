# ADR 0145: the host API is internal to one release, and the Node API ends with init

> Status: accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#862 with [ADR 0142](./0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md). It takes the host-API half of the draft in garamsh/naru#532 (closed unmerged, garamsh/naru#480), whose Node-API half ends with init. It supersedes by reference the ADRs listed under Decision items 6 and 7; their bodies are not edited.

## Context

- `docs/convention/interfaces.md` binds a boundary between components built, released or deployed separately: a versioned public interface, a conformance test, more than one implementation, and stated compatibility rules. It does not bind a boundary inside one build and one release.
- The Machine API meets it ([ADR 0108](./0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md) item 2, [ADR 0134](./0134-the-machine-api-has-numbered-spec-releases-a-server-answers-with-its-capabilities-and-an-openapi-description-checked-against-the-go-types-amending-adr-0108-item-2.md)). The host API does not: it states no compatibility rules, is not versioned apart from the release, and `lib/hostapi/hostapitest` checks exposures only ([ADR 0107](./0107-an-exposed-ports-protocol-is-one-type-spelled-tcp-or-udp-in-lib-wire-that-orchs-api-the-host-api-and-hostd-share-amending-adr-0085-items-4-and-6.md)).
- The host API's callers in this repository are orch (`orch/internal/hostclient`), `naructl` (`naructl/internal/client/host.go`) and the QEMU tests' `hostcli` (`tooling/qemu/internal/hostcli`), found by `grep -rln 'hostapi.NewClient' --include=*.go .`. Its types and client are `lib/hostapi`, and `naru-hostd` serves it.
- The Node API is init's (`lib/init/api`, [ADR 0017](./0017-the-node-api-is-served-by-init-over-mutual-tls-from-its-own-authority-and-naructl-is-its-client.md)): reading a Node, applying its configuration ([ADR 0018](./0018-a-nodes-configuration-is-a-base-and-numbered-revisions-stored-on-the-data-disk-and-changed-by-merge-patch.md)), rebooting it ([ADR 0022](./0022-a-node-is-rebooted-through-the-node-api-by-post-v1-reboot-or-the-reboot-apply-mode-and-init-answers-before-it-stops.md)), upgrading it, adding extensions and forwarding to the signer ([ADR 0057](./0057-an-operator-reaches-the-signer-through-the-node-apis-admin-role-which-forwards-v1-signer-to-the-signers-unix-socket-and-adds-no-authority.md)). With init gone ([ADR 0142](./0142-naru-is-a-service-on-a-general-linux-host-and-no-longer-a-node-operating-system.md)), each of those is the distribution's or a daemon's own: systemd shows and restarts a service, the package manager upgrades ([ADR 0144](./0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)), and a daemon reads its own configuration files.

## Decision

**The host API is the contract between `naru-hostd` and the callers of the same release, with no promise across releases. The Node API is not carried over: there is no API for the host itself.**

1. **The host API is internal to one release.** It is the contract between `naru-hostd` and orch, and between `naru-hostd` and the tools of this repository, of the same release; it carries no compatibility promise across releases, and a caller outside the repository does not rely on it. A caller that wants to run a Machine uses the Machine API.
2. **What that says.** `lib/hostapi` stays a public Go module, because `host/`, `orch/`, `naructl/` and `tooling/` import it (structure.md: a `lib/` module's packages are public), and its README says it is not a public interface. A change to the host API is made in one pull request that changes hostd and every caller, and ADR 0107's `hostapitest` stays as the check of the boundary its callers share.
3. **Mixed releases.** An orch and a hostd of different releases are supported only for the length of an upgrade. How long that is, and in which order hosts and control hosts are upgraded, is not decided here.
4. **The Node API ends with init.** No daemon takes over its endpoints. A host's services, logs and time are systemd's and the distribution's; an upgrade is the package manager's ([ADR 0144](./0144-naru-is-installed-and-upgraded-as-signed-deb-and-rpm-packages-that-run-its-daemons-as-systemd-units-and-the-guest-kernel-ships-as-a-package-with-its-sources.md)); a reboot is the operator's; a daemon's configuration is its files, not a document applied over the network.
5. **The signer is reached without the Node API.** The forward of [ADR 0057](./0057-an-operator-reaches-the-signer-through-the-node-apis-admin-role-which-forwards-v1-signer-to-the-signers-unix-socket-and-adds-no-authority.md) goes with it. How an operator reaches the signer from off the host is garamsh/mica#863's; on the signer's host, its unix socket stays as now.
6. **Superseded by reference**, their subject being the Node API: [ADR 0017](./0017-the-node-api-is-served-by-init-over-mutual-tls-from-its-own-authority-and-naructl-is-its-client.md), [0018](./0018-a-nodes-configuration-is-a-base-and-numbered-revisions-stored-on-the-data-disk-and-changed-by-merge-patch.md), [0022](./0022-a-node-is-rebooted-through-the-node-api-by-post-v1-reboot-or-the-reboot-apply-mode-and-init-answers-before-it-stops.md) and [0057](./0057-an-operator-reaches-the-signer-through-the-node-apis-admin-role-which-forwards-v1-signer-to-the-signers-unix-socket-and-adds-no-authority.md).
7. **Superseded in part by reference**, the rest of each standing:
   - [ADR 0100](./0100-a-nodes-api-takes-a-signer-issued-certificates-role-from-its-unit-through-the-table-the-host-api-reads-and-a-joined-hosts-client-ca-holds-orchs-callers-authorities-beside-the-profiles-amending-adr-0080.md) items 3 and 4 (the Node API's trust set and `naructl`'s Node API commands); the one role table stays.
   - [ADR 0125](./0125-a-signer-issues-its-own-node-a-host-certificate-which-the-node-api-and-hostd-serve-and-the-apis-trust-the-signers-operator-and-orch-authorities-so-no-person-makes-their-authorities-superseding-adr-0017-and-0121-in-part.md) item 5 as it names the Node API, and items 6 and 7; hostd's serving pair and pool stay.
   - [ADR 0126](./0126-naru-signer-init-prints-the-host-authority-a-joined-hosts-node-api-trusts-the-re-signings-hostd-keeps-and-the-signer-commands-reach-a-nodes-api-as-their-person.md) items 2 and 3 (the Node API's trust of the re-signings, and the signer commands through it).
   - [ADR 0133](./0133-the-person-made-client-authorities-are-refused-where-naru-does-not-write-them-and-a-joined-hosts-derived-client-ca-stays-superseding-adr-0125-in-part.md) item 2 (the Node API of a signer's Node).

## Options considered

- **Make the host API public.** Every call would be held to a version, a conformance test and a second implementation. Its shape follows orch's moves and fences, which no other control plane is built to use, so the promise would constrain orch for no caller.
- **Keep a Node API, served by a daemon.** It would re-implement on a general host what systemd, the package manager and the operator's tools already do, for a client nobody outside naru uses.
- **Make the Node API public, as garamsh/naru#532 drafted.** It assumed init stays; with init gone it has nothing to serve.
- **Host API internal, no Node API (taken).**

## Consequences

- [host.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/host.md) and `lib/hostapi`'s README state the decision.
- `naructl`'s Node API commands and `lib/init/api` go with init in garamsh/mica#867; until then they keep working on an image host.
- The follow-ups garamsh/naru#532 listed for a public Node API (its specification, OpenAPI description, library and conformance) are not filed.

## Signs the decision was wrong

- A control plane other than orch is built on the host API, or a request for one is made.
- A tool outside the repository needs a host API call to do what the Machine API does not offer.
- Operators script around the missing Node API to read or change many hosts at once, and ask for one back.
