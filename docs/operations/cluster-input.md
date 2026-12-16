# The input of a new cluster's hosts

What the provisioning of each host of a new cluster of package hosts puts on it before the operator runs [new-cluster.md](./new-cluster.md): the packages, the state disk, the network, the cluster file and mvmd's template. aurora's Terraform (garamsh/aurora#1078) writes these; this repository writes none of them on a host. Why the cluster is built this way is [ADR 0091](../architecture/adr/0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md).

Checked as [README.md](./README.md) states. The cluster file's format is what `mvmctl gen cluster-host` reads, and the example in section 4 is read and checked by `mvmctl/internal/cluster`'s tests; the rest is read, not run on a host.

## Contents
- Each host
- 1. The packages
- 2. The state disk
- 3. The network
- 4. The cluster file
- 5. mvmd's template
- What the provisioning leaves to the operator

## Each host

A Debian or Ubuntu x86_64 VM with `/dev/kvm` (nested virtualisation on the hypervisor), cgroup v2, a kernel with `CONFIG_FS_VERITY` and Landlock ABI 6, two disks (the root disk and the state disk) and one network interface on the LAN with a static address. Every member runs the same units: `mvm-signer`, `mvm-orchd`, `mvmd`, `mvm-hostd` and `sluice`, the egress gateway, which `mvm-hostd` starts. Three members are the first cluster; the count is odd. A host that runs Machines alone, listed under `hosts` in the cluster file, runs `mvmd`, `mvm-hostd` and `sluice` and takes the six packages of section 1 other than `mvm-signer` and `mvm-orchd`.

## 1. The packages

Kept apart from everything below, so that changing where they come from changes nothing else.

| Package | Why every member needs it |
|---|---|
| `mvmctl` | the host check, which every unit requires, and `mvmctl gen cluster-host` |
| `mvm-guest` | the guest kernel and initrds mvmd's template names |
| `mvm-vmm-firecracker` | Firecracker and its `vmm.json`, which fills the template's VMM path and digest; `mvmd` depends on it |
| `mvmd` | the runtime, its unit and the image cache's mount unit |
| `sluice` | the egress gateway, from the sluice release mvmd pins, `https://dl.garam.sh/sluice/<sluice tag>/`; `mvm-hostd` depends on it at exactly that version |
| `mvm-hostd` | the host API |
| `mvm-signer` | the member's signer |
| `mvm-orchd` | the member's orch |

The seven of mvmd come from one release: each depends on the others at that exact version. `sluice` comes from the sluice release that one pins ([ADR 0151](../architecture/adr/0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mvmd-pins-one-sluice-release-by-the-tag-of-its-modules-and-mvm-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)).

- **Now (temporary):** each package file is a release asset, given as its URL and its SHA-256 from the release's `SHA256SUMS`. The provisioning downloads each, checks it with `sha256sum --check`, and installs them together: `apt install ./mvmctl_<version>_amd64.deb ./mvm-guest_<version>_amd64.deb ./mvm-vmm-firecracker_<version>_amd64.deb ./mvmd_<version>_amd64.deb ./sluice_<sluice version>_amd64.deb ./mvm-hostd_<version>_amd64.deb ./mvm-signer_<version>_amd64.deb ./mvm-orchd_<version>_amd64.deb`. A file whose SHA-256 differs is not installed, and the provisioning stops.
- **Later:** the packages come from the repository under garam.sh, verified by the signing key (#952, #953): the provisioning adds the repository and its key, and runs `apt install mvmctl mvm-guest mvm-vmm-firecracker mvmd mvm-hostd mvm-signer mvm-orchd`, with `sluice` installed from its own release first. The rest of this input stays as it is.

Installing starts and enables nothing ([install.md](./install.md)).

## 2. The state disk

- **Format:** ext4 with the `verity` feature: `mkfs.ext4 -O verity -L mvmd-state <device>`, on the state disk's whole device. Not XFS: XFS has no fs-verity, and mvmd's image cache needs it (naru ADR 0143, [ADR 0087](../architecture/adr/0087-a-desktop-hosts-image-cache-is-an-ext4-with-fs-verity-in-a-file-the-mvmd-package-turns-ipv4-forwarding-on-and-the-host-check-names-why-landlock-abi-6-is-missing.md)). A disk that held XFS is formatted again; its data is dropped, with no migration (#963).
- **Mount:** `/var/lib/mvmd`, mvmd's state directory, by an `/etc/fstab` line `LABEL=mvmd-state /var/lib/mvmd ext4 defaults 0 2`. `mvmd.service` and `mvm-host-check.service` require the mounts of `/var/lib/mvmd/images`, so systemd mounts it before either starts.
- **The check:** `mvm-host-check.service` runs `mvmctl host check`, which every unit requires. On a state directory that takes no fs-verity it fails and names why (on XFS, that the image cache `/var/lib/mvmd/images` is on XFS, which has no fs-verity), and no daemon starts. `mvmctl host image-cache` is not needed where the disk is formatted as above.
- **The rest of the host's state** (`/var/lib/mvm-signer`, `/var/lib/mvm-orchd`, `/var/lib/mvm-hostd`: the signer's directory, orch's etcd, hostd's key) stays on the root disk, which needs no fs-verity.

## 3. The network

- **Static addresses:** each member keeps the address it has now on the LAN, set statically on its interface (no DHCP lease that can change), with the LAN's router as the default route and a resolver. The address is the member's `address` in the cluster file, which its certificates name: changing it later means new certificates.
- **Hostname:** each member's hostname is its `name` in the cluster file, so `mvmctl gen cluster-host` finds it without `--host`.
- **No bridge or VLAN** of its own: the interface stays on the existing network, and the firewall `mvm-hostd` writes keeps the Machines off the LAN ([ADR 0088](../architecture/adr/0088-a-host-forbids-every-machine-its-lan-prefixes-and-a-direct-egress-exception-never-reaches-one-amending-adr-0081-item-2.md); the decision on #866).
- **Between the members**, on their addresses: TCP 7500 (orch's API), 7501 and 7502 (etcd's peers and clients), 7601 (the signer's peers), 7443 (the host API) and UDP 51820 (the tunnel between the hosts' Machines); from the operator's workstation, TCP 7500 and SSH. On aurora's LAN nothing filters between the hosts; the list is for a host firewall that does.

## 4. The cluster file

`/etc/mvmd/cluster.json`, mode 0644, owned by root, **the same on every member**. It holds no secret. Version 1:

```json
{
  "version": 1,
  "members": [
    {"name": "naru-1", "address": "192.168.0.31", "machinePrefix": "10.77.1.0/24"},
    {"name": "naru-2", "address": "192.168.0.32", "machinePrefix": "10.77.2.0/24"},
    {"name": "naru-3", "address": "192.168.0.33", "machinePrefix": "10.77.3.0/24"}
  ],
  "managementPrefix": "192.168.0.0/24",
  "egressInterface": "eth0",
  "forbiddenPrefixes": ["192.168.0.0/24"],
  "region": "aurora",
  "labels": {"pool": "bots"},
  "machineZone": "garam.run"
}
```

A host that runs Machines alone is added as `"hosts": [{"name": "naru-4", "address": "192.168.0.34", "machinePrefix": "10.77.4.0/24"}]`; the other members' templates then list its prefix in `no_masquerade` too (section 5).

The names and addresses are examples; aurora's are its current nodes'.

| Key | Required | What it is | Checked |
|---|---|---|---|
| `version` | yes | `1` | another version is refused |
| `members` | yes | the members, **in order: the first one listed is the one that bootstraps the cluster**, and the others join it | an odd count |
| `members[].name` | yes | the host's ID, its signer's Node and its orch member's name, and its hostname | a DNS label (lower-case letters, digits, hyphens), unique |
| `members[].address` | yes | the member's static IPv4 address | inside `managementPrefix`, unique |
| `members[].machinePrefix` | yes | the prefix the member's Machines take their addresses from; its first address is their gateway | a masked IPv4 prefix of `/30` or wider, overlapping no other member's, `managementPrefix` or a forbidden prefix |
| `hosts` | no | the hosts that run Machines alone, with no signer and no orch member ([new-cluster.md](./new-cluster.md) §A host that runs Machines alone); each entry has the fields of a member | names, addresses and prefixes checked with the members', and no count |
| `managementPrefix` | yes | the LAN the members reach each other on | a masked IPv4 prefix |
| `egressInterface` | yes | the interface a Machine's traffic leaves by, the one with the static address | not empty |
| `forbiddenPrefixes` | no | every prefix of the LAN no Machine may reach, IPv4 and IPv6: for aurora `192.168.0.0/24` (the Proxmox hosts, the Talos nodes, the gateway 192.168.0.90 and the router), and the LAN's IPv6 prefixes if it has any | each masked |
| `region` | yes | the region each member is admitted in and reports | not empty |
| `labels` | no | the labels each member is admitted with and reports | |
| `machineZone` | no | the zone of the Machines' stable names, which has every orch member serve the Machine API on TCP 7600 | a DNS name |

`mvmctl gen cluster-host` refuses a file that fails any check, names every failure at once, and writes nothing. A key the table does not name is refused, so a misspelt key is not read as an absent one. Machines reach garam by its public names (such as `machine.garam.sh:8443`), not by an address of the LAN.

## 5. mvmd's template

`/etc/mvmd/mvmd.json.tmpl`, the packaged `/usr/share/mvmd/mvmd.json.tmpl` with one change for the member, its `network`: the member's own Machine prefix, its first address as gateway and resolver, and the other members' prefixes, which a Machine's traffic to another host reaches with its own source address through the tunnel:

```json
"network": {
  "ipv4_prefix": "10.77.1.0/24",
  "ipv4_gateway": "10.77.1.1",
  "resolvers": ["10.77.1.1"],
  "no_masquerade": ["10.77.2.0/24", "10.77.3.0/24"]
}
```

Leave the `{{json ...}}` actions as they are, Firecracker's path and digest among them: `mvmd.service` renders the template over the installed guest manifest and `mvm-vmm-firecracker`'s `vmm.json` at each start ([install.md](./install.md) steps 3 and 4).

## What the provisioning leaves to the operator

Everything that holds a key or needs root's: the recovery key, root's request and person file, each signer's initialisation or join, orch's certificates, the enrollment keys and the admissions. No unit is enabled by the provisioning. [new-cluster.md](./new-cluster.md) is those steps, in order.
