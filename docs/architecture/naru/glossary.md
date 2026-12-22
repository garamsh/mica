# Glossary

> PR #1250 removed orch, the signer, the proxy, `mvm-hostd`, the host mesh and the Machine API with the old cluster (garamsh/mvmd#1148). What this document says of them describes the code before that PR, which its links to removed documents point at; garamsh/mvmd#867 removed the Node image and init.

The words the architecture documents use, what each names, and the flag, field or path it maps to. A document uses a term as this file defines it; where a document needs a second meaning, it says so in its own words.

## Contents
- Machines and what runs on them
- Groups of machines
- How a host comes to be in a fleet
- People and authorities
- Code layout

## Machines and what runs on them

| Term | Meaning | Maps to |
|---|---|---|
| host | A Linux system that runs mvmd and so serves microVMs: a distribution the operator installs naru's packages on (ADR 0142, ADR 0144). Often hardware, and it can itself be a virtual machine. | `mvmctl host check` |
| microVM | A virtual machine that mvmd runs on a host. | mvmd's runtime API |
| Machine | Two meanings, and a document says which. mvmd's word for a microVM on one host, which these documents write microVM and keep as Machine where they quote mvmd, and in the Machine prefix. And naru's resource of the Machine API: a Machine across hosts that a caller names and orch places, moves and routes; on its host it is one microVM at a time ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md)). | the Machine prefix: the /24 orch gives a host for its microVMs (`spec.host.network`, [orch.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/orch.md)); `PUT /machines/v1alpha1/machines/{name}` ([ADR 0108](./adr/0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md), decided, not built) |
| use | A service above naru that calls the Machine API only and maps its own names to Machines: garam's Workspace, a later Function service. | none in naru: naru knows no use |
| shape | What a use asks of a Machine's host instead of naming one: region, labels and GPUs. | `shape` of a Machine ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md) §Placement) |
| capability | What a Machine can do on its host, reported per Machine: the snapshot and move kinds, resize, GPUs. | `status.capabilities` ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md) §The API) |
| stable name | A Machine's name in the zone, `m-<id>.<zone>` for its default service and `m-<service>--<id>.<zone>` for another, which no move changes. | the Machine API's `status.address`; `--machine-zone` ([proxy.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/proxy.md)) |
| alias | A hostname a use publishes for one of its Machines, in a domain the operator granted the caller and never in the zone. | `PUT /machines/v1alpha1/aliases/{hostname}` ([proxy.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/proxy.md)) |
| mesh address | A host's own /32 on its WireGuard tunnel, from the profile's `meshPool`, from which its traffic to other hosts goes. | `GET /v1/tunnel`; `meshPool` ([ADR 0113](./adr/0113-hosts-form-a-wireguard-mesh-with-an-address-each-hosts-that-cannot-be-reached-dial-out-to-relays-and-orch-rotates-every-hosts-key-amending-adr-0045-item-5-adr-0048-item-5-and-adr-0049-item-6.md)) |
| relay | A reachable host that carries the mesh for hosts nobody can dial. | `naru.garam.sh/relay` ([ADR 0113](./adr/0113-hosts-form-a-wireguard-mesh-with-an-address-each-hosts-that-cannot-be-reached-dial-out-to-relays-and-orch-rotates-every-hosts-key-amending-adr-0045-item-5-adr-0048-item-5-and-adr-0049-item-6.md)) |
| volume | A disk of a Machine that lives as long as the Machine and moves with it; the root disk does not. | `volumes` of a Machine; an mvmd disk on its host |
| binding | Orch's record of the host a Machine is placed on and the epoch of that placement; the microVM is `m-<id>-<epoch>`. | `/naru/orch/machines/` ([machines.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md) §State) |
| member | One of three things, and a document says which. A control host's member of orch (`mvm-orchd` with its etcd). A member of a group: the record of one microVM. A member of a network: a microVM's address. | `spec.orch` ([orch.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/orch.md)); `GET /v1/groups` ([groups.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/groups.md)); `PUT /v1/networks/{name}` ([host.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/host.md)) |

The word Node in the older documents named the physical machine, and `boundaries.md` said so. It does not: a Node was a system naru's init booted, possibly a microVM ([ADR 0034](./adr/0034-a-node-boots-as-a-microvm-from-a-guest-kernel-and-initramfs-the-image-carries-as-a-boot-set.md)), and a physical machine is a host.

## Groups of machines

| Term | Meaning | Maps to |
|---|---|---|
| fleet | The hosts one orch has admitted, which it builds from one host profile and reaches through the host API. | `mvmctl host list`; `mvmctl host profile`; `GET /v1/profile`; the console's `Fleet` ([console.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/console.md)) |
| control host | A host that runs a member of orch and, with it, the signer. | `spec.orch`, `spec.signer`; the `naru-orch` system extension ([ADR 0055](./adr/0055-orch-and-the-signer-are-delivered-as-a-system-extension-a-squashfs-image-init-mounts-read-only.md)) |

## How a host comes to be in a fleet

| Term | Meaning | Maps to |
|---|---|---|
| enrollment key | The secret in a join form that lets one host ask to enroll, within 24 hours; the host's admission spends it. Orch keeps only its hash. | `mvmctl enroll-key create`, `mvmctl enroll-key revoke` |
| admission | An operator's approval of a pending host, after which orch builds the host's configuration and has the signer issue its certificate. | `mvmctl host admit`; `POST /v1/admit` |

## People and authorities

| Term | Meaning | Maps to |
|---|---|---|
| caller | A use's provider at the place it runs, holding a certificate of the role `caller` named by its CommonName, which reaches only the Machine API and its own Machines. It registers once with a one-time token and renews itself ([ADR 0108](./adr/0108-orch-serves-a-versioned-machine-api-that-names-machines-and-never-hosts-to-callers-holding-a-signer-issued-caller-certificate.md), [ADR 0116](./adr/0116-a-caller-registers-once-with-a-one-time-token-root-asks-the-signer-for-and-a-key-it-makes-where-it-runs-and-renews-its-own-certificate-superseding-adr-0108-item-4s-issuance.md); the signer's calls are built, the Machine API is not). | `mvmctl caller token`, `mvmctl caller revoke`; the signer's `POST /v1/caller-register`, `POST /v1/caller-renew` and `POST /v1/revoke-caller` |
| operator | A person who runs a fleet. The signer's role `operator` is the certificate that person holds; it signs admission statements and can revoke any serial that is not root's. | `mvmctl operator add`, `mvmctl operator revoke`; [signer.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/signer.md) |
| root person | The person who holds the root certificate and its encrypted person file. Root alone issues operator, reader, automation and orch certificates. A new root comes from `mvm-signer init` or from the recovery key's reissue. | `mvmctl operator request`, `mvmctl operator person`; `mvmctl signer reissue-root` |
| the four authorities | What a signer answers to `GET /v1/ca`: the host authority, the operator authority and the orch authority, which sign certificates, and the revocation key, which signs the revocation list. All four are in the signer's private directory. | `lib/identity` `Authorities`; `mvmctl signer ca`; [signer.md](https://github.com/garamsh/mvmd/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/signer.md) |

## Code layout

| Term | Meaning | Maps to |
|---|---|---|
| unit | A top-level folder of one responsibility, of one or more Go modules, that imports no other unit. | `host/`, `mvmctl/`, `tooling/` ([structure.md](./structure.md)) |
| module | A Go module: a folder with a `go.mod`, listed in `go.work`. A unit has one or more; `lib/` is not a unit and holds one module per library. | `go.work`; `make lint-imports` |
