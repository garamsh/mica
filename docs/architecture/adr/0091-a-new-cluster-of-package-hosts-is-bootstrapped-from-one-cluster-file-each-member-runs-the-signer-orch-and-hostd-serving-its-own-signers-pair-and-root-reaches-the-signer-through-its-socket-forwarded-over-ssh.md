# ADR 0091: A new cluster of package hosts is bootstrapped from one cluster file, each member runs the signer, orch and hostd serving its own signer's pair, and root reaches the signer through its socket forwarded over SSH

> Status: retired by PR #1250: the package-host cluster of the signer, orch and mica-hostd was removed (garamsh/mica#1148); it was accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #963. It answers, for the members of a new cluster, the open question of [naru/target.md](../naru/target.md) "How a host joins orch without init's handoff", and decides for them what item 5 of naru [ADR 0145](../naru/adr/0145-the-host-api-is-internal-to-one-release-and-the-node-api-ends-with-init.md) left to #863: how an operator reaches the signer from off its host. The constraints are the Naru Lead's on #963, from sauce's answers: a new cluster is bootstrapped and nothing joins the cluster of image hosts (comment of 2026-12-11T15:35:27Z), its old data is dropped with no migration (15:38:38Z), the separation from the LAN is hostd's firewall alone (15:38:38Z; [ADR 0088](./0088-a-host-forbids-every-machine-its-lan-prefixes-and-a-direct-egress-exception-never-reaches-one-amending-adr-0081-item-2.md)), aurora's Terraform (garamsh/aurora#1078) follows the input this repository specifies (15:42:06Z), and the install from a release asset's URL and SHA-256 is temporary and kept apart from the signing key (#952) and garam.sh (#953) (15:29:28Z).

## Context

- **What init did.** On an image host, init ran `mica-signer init`, `join-key` and `join` from `spec.signer`, wrote orch's files from `spec.orch`, gave `mica-hostd` the signer's pair with `--signer-pair` and restarted it when the signer renewed that pair (naru ADR 0125), and the operator reached the signer through the Node API (naru ADR 0057). naru ADR 0142 and 0145 end all of it: a package host has systemd units that read `/etc/mica/<unit>.env`, and no one writes those files or restarts a unit on a change.
- **What the fleet tests did instead.** `tooling/qemu/fleet` ran the signer and orch on control hosts and `mica-hostd` on other hosts with a serving pair from a test authority of the harness, which orch's `--host-ca` trusted beside the signer's. No real host has that authority.
- **The signer renews in place.** `RenewNode` writes the new pair to the node directory and revokes the old serial in the same commit; a hostd that keeps serving the pair it loaded at start is refused by orch from the next revocation sync on.
- **The first cluster is three hosts on a home LAN** with static addresses (#866): each runs Machines, so each runs everything.

## Decision

**A new cluster is bootstrapped from one cluster file, the same on every member, from which `mica gen cluster-host` renders each unit's flags; every member runs the signer, a member of orch and `mica-hostd`, which serves the pair its own signer issues and follows its renewals; root reaches a signer through its unix socket forwarded over SSH; and the procedure is `docs/operations/new-cluster.md`.**

1. **The cluster file.** `/etc/mica/cluster.json`, version 1, holds the members in order (each a name, a static IPv4 address and a Machine prefix), the management prefix that holds their addresses, the egress interface, the forbidden prefixes, the region, optional labels and an optional Machine zone ([docs/operations/cluster-input.md](../../operations/cluster-input.md)). The first member listed bootstraps; the count is odd. `mica gen cluster-host --unit signer|orchd|hostd` reads it, checks it, and writes `/etc/mica/mica-<unit>.env` for the member named by `--host` (the hostname by default); hostd's also needs `--orch-ca-sha256`, which exists only once the first signer is initialised, and writes `/etc/mica/hostd/host.json`. The flags are the installed release's, so the provisioning writes the file and not the flags.
2. **Each member runs all three.** The signer serves its socket, a peer listener at the member's address, and its own Node, the member's name and address (`--node-id`, `--node-name`, `--node-dir`). The first member's signer is initialised with `mica-signer init`; each other's makes a join key, which root authorises (`mica signer authorise-replica`), and joins the first with `mica-signer join`, both as the signer's user before the unit starts. Orch is one static initial cluster of every member (`--initial-cluster`, state `new`), each member's certificate issued by root through the signer. `mica-hostd` serves the node directory's pair with `--signer-pair`, enrolls with its own member's orch under the member's name with an enrollment key, reads the revocation list from its own signer's socket, and is admitted by its pairing code; orch's `--host-ca` is the signer's host authority alone.
3. **Root reaches the signer over SSH.** No listener is added: the operator forwards the first member's socket, `/run/mica-signer/signer.sock`, to the workstation with OpenSSH (`ssh -L <local socket>:/run/mica-signer/signer.sock`) as a user that may open it (root, or a member of `mica-signer`), and runs the signer commands there with `--socket`, as the fleet harness does. Root's person file and the recovery key stay on the workstation; every request is signed there, and the socket adds no authority.
4. **hostd follows a signer's pair.** With `--signer-pair`, `mica-hostd` reads its pair again at the next handshake after either file changes (`api.Serving.Follow`), keeping the pair it served while the files do not hold one, so a renewal reaches clients with no restart.
5. **The packages are an input of their own.** The cluster file names no package and no source. The provisioning installs the packages first, from release assets checked against their SHA-256 while that is the only path, and later from a repository under garam.sh with the signing key; changing the source changes nothing else.

## Options considered

- **The provisioning writes each unit's flags itself.** Terraform would carry micad's flags, which change between releases, and a release that renames one would break hosts that upgrade. One file and a renderer in the release keep the flags with the binaries.
- **A daemon that runs the bootstrap**, init's job without init. It would hold root's authorisations and the order of the steps; root's key stays on the workstation, so the steps that need it are the operator's anyway, and the rest is three units' flags.
- **Orch grown by `--join`** from the first member, as a cluster that adds members does. It needs the first member up and a join per member; a new cluster of known members starts from one static list, and `--join` stays for adding a member later.
- **A network listener for the signer** (the Node API's forward, or the peer listener widened). Either adds an endpoint that only root's signed requests use, beside SSH, which every member runs already; a forwarded socket keeps the signer on its host.
- **A pair for hostd from root, issued offline per member.** Root would renew it by hand every year; the signer already issues and renews its own Node's.
- **Restart hostd from a systemd path unit on the node directory.** It ends hostd's connections and the unit is one more file per host; reading the pair at the next handshake does neither.

## Consequences

- Each member needs the signer, orch, hostd, micad and their packages; a host that runs Machines and no signer has no pair to serve before its admission, which #977 settles. The fleet tests' hosts keep the harness's authority until then; the members of `fleetOpts.cluster` use none.
- The first member's signer is the replicas' peer only for their join; once joined, each serves its own host and orch member, and the cluster keeps a quorum with any one member gone.
- An operator who adds a fourth member uses orch's `--join` and a signer join, with its own flags; the cluster file of version 1 is for the bootstrap.
- A member's name is its host ID, its signer's Node and its orch member's name, so a rename is a new member.

## Signs the decision was wrong

- The rendered flags need a per-member exception often enough that the cluster file grows into each unit's flags.
- Forwarding the socket over SSH proves unworkable where an operator has no shell on the members, which would need a signer listener after all.
- A renewal is missed: a member's hostd serves a revoked pair, because the files changed in a way the follow does not see.

## Errata

- 2026-12-12: the Consequences' first item left a host that runs Machines and no signer without a pair before its admission and kept the harness's authority for the fleet tests' hosts; [ADR 0092](./0092-a-package-host-that-runs-no-signer-holds-no-pair-before-its-admission-and-serves-the-certificate-its-admission-had-the-signer-issue-from-the-next-handshake-on.md) settles both, and the fleet tests' hosts use no test authority.
