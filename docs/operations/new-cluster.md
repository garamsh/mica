# Bootstrapping a new cluster of package hosts

The operator's steps from three provisioned package hosts to one cluster: the first host's signer initialised, the others' joined to it, orch one etcd cluster of the three, and each host's `mvm-hostd` enrolled and admitted; and, for a host that runs Machines alone, the steps that join it to the cluster. No init and no Node API take part, and nothing joins a cluster of image hosts: the cluster is new, and an old one's data is not carried over ([ADR 0091](../architecture/adr/0091-a-new-cluster-of-package-hosts-is-bootstrapped-from-one-cluster-file-each-member-runs-the-signer-orch-and-hostd-serving-its-own-signers-pair-and-root-reaches-the-signer-through-its-socket-forwarded-over-ssh.md)). A host that serves the Machine API alone, with no orch, is set up with `mvmctl setup single-host` instead ([naru/set-up-a-single-host.md](./naru/set-up-a-single-host.md)).

Checked as [README.md](./README.md) states. The commands' flags are checked against `mvmctl` by its tests; the fleet scenario `TestFleet_ThreePackageHostsBootstrapANewClusterFromOneFileAndEachServesItsOwnSignersPair` (`tooling/qemu/fleet`) runs these steps on three VMs, with the harness in the operator's place, and needs KVM. Where a step was not run that way it says so.

## Contents
- Before you start
- The first member's signer
- Root's person file and the signer from the workstation
- The other members' signers
- Orch
- The hosts
- Check the cluster
- A host that runs Machines alone
- Starting over

## Before you start

- **Each member is provisioned** as [cluster-input.md](./cluster-input.md) says: the packages, the state disk, its static address and hostname, `/etc/mvmd/cluster.json` (the same on all) and mvmd's template. No unit is enabled yet. On each, as root:

  ```
  systemctl start mvm-host-check
  systemctl status mvm-host-check
  ```

  `status` shows `active (exited)`. A host that misses a condition shows `failed`, and `journalctl -u mvm-host-check` names it, such as a state disk on XFS; no unit starts on that host until it is fixed.
- **The workstation** has `mvmctl` of the same release, SSH to each member as root, and a private directory `<dir>` that keeps root's key, root's person file and the recovery key. `<pass>` is a file holding the passphrase they are encrypted with. Values in angle brackets are yours; `<first>` is the first member's address in the cluster file, `<name>` and `<address>` a member's.
- **Order:** the first member listed in the cluster file bootstraps; every step on "each other member" runs after the first member's.

## The first member's signer

1. **On the workstation**, the recovery key and root's request:

   ```
   mvmctl orch init --out-dir <dir> --passphrase-file <pass>
   mvmctl operator request --name root --key-out <dir>/root.key --csr-out <dir>/root.csr
   ```

   They print `mvmctl: wrote <dir>/recovery.key (encrypted; keep it and its passphrase apart from the control host) and <dir>/recovery.pub (give it to mvm-orchd as --recovery-public-key)` and `mvmctl: wrote the key <dir>/root.key (0600) and the certificate request <dir>/root.csr for root`. Keep `recovery.key` and its passphrase off every member.
2. **Copy** `<dir>/recovery.pub` and `<dir>/root.csr` to the first member's `/etc/mvmd/signer/` (`scp`; neither is secret).
3. **On the first member**, initialise the signer as its user, then start it:

   ```
   install -d -o mvm-signer -g mvm-signer -m 0700 /var/lib/mvm-signer
   install -d -o mvm-signer -g mvm-signer -m 0755 /var/lib/mvm-signer-setup
   runuser -u mvm-signer -- mvm-signer init --dir /var/lib/mvm-signer \
     --recovery-public /etc/mvmd/signer/recovery.pub --root-csr /etc/mvmd/signer/root.csr \
     --root-cert /var/lib/mvm-signer-setup/root.crt --revocation-public-key /var/lib/mvm-signer-setup/revocation.pub
   mvmctl gen cluster-host --unit signer
   systemctl enable --now mvm-signer
   ```

   `init` prints three PEM blocks under `root certificate:`, `revocation public key:` and `host authority:`; none is secret. `gen cluster-host` prints `wrote /etc/mvmd/mvm-signer.env`. Within a few seconds `journalctl -u mvm-signer` shows `issued the signer's own Node a host certificate` with `host_id` the member's name: that is the pair the member's hostd will serve, in `/var/lib/mvm-signer/node/`.
4. **Copy back** to `<dir>`: `/var/lib/mvm-signer-setup/root.crt` and `/var/lib/mvm-signer-setup/revocation.pub`.

## Root's person file and the signer from the workstation

5. **Root's person file:**

   ```
   mvmctl operator person --key <dir>/root.key --cert <dir>/root.crt --passphrase-file <pass> --out <dir>/root.person
   ```

   It prints `mvmctl: wrote <dir>/root.person for root (root, serial <serial>) and removed the plain key`.
6. **Forward the first member's signer socket** to the workstation over SSH, and leave it running in its own terminal for every step below that takes `--socket`:

   ```
   ssh -N -o StreamLocalBindUnlink=yes -L <dir>/signer.sock:/run/mvm-signer/signer.sock root@<first>
   ```

   The socket adds no authority: each request root makes is signed on the workstation with root's person file (ADR 0091 item 3). (read: the fleet harness forwards the socket the same way, with its own SSH client.)
7. **The authorities**, read from the signer:

   ```
   mvmctl signer ca --socket <dir>/signer.sock
   mvmctl signer ca --socket <dir>/signer.sock --authority host
   mvmctl orch ca --socket <dir>/signer.sock
   ```

   Each prints, per authority, a line `# <name> authority, key SHA-256 <hex>` and its PEM. Save the first command's output as `<dir>/authorities.pem` (the orch, operator and host authorities, which orch trusts its callers by), the second's as `<dir>/host-ca.pem`, and the third's as `<dir>/orch-ca.pem`. The `<hex>` on the orch authority's line is `<orch-ca-sha256>`, which each hostd pins orch by. The comment lines are ignored where the files are read.

## The other members' signers

For each other member `<name>`, one at a time:

8. **On the member**, make its join key:

   ```
   install -d -o mvm-signer -g mvm-signer -m 0700 /var/lib/mvm-signer
   install -d -o mvm-signer -g mvm-signer -m 0755 /var/lib/mvm-signer-setup
   runuser -u mvm-signer -- mvm-signer join-key --dir /var/lib/mvm-signer --out /var/lib/mvm-signer-setup/join.pub
   ```

   It prints `join key (base64, the raw 32 bytes of the public key):` and the key. Save the key to `<dir>/join-<name>.key` on the workstation.
9. **On the workstation**, root authorises it:

   ```
   mvmctl signer authorise-replica --admin <dir>/root.person --passphrase-file <pass> \
     --host-id <name> --join-key <dir>/join-<name>.key --out <dir>/authorisation-<name>
   ```

   It prints `mvmctl: wrote root's authorisation for the signer of <name> to <dir>/authorisation-<name>; it expires in 2m0s`. The join of step 10 must run within those two minutes; past them, run this step again.
10. **On the member**, with `<dir>/authorisation-<name>` copied to `/etc/mvmd/signer/authorisation` and `<dir>/orch-ca.pem` to `/etc/mvmd/signer/peer-ca.pem`:

    ```
    runuser -u mvm-signer -- mvm-signer join --dir /var/lib/mvm-signer --host-id <name> \
      --peer https://<first>:7601 --peer-ca /etc/mvmd/signer/peer-ca.pem --authorisation /etc/mvmd/signer/authorisation
    mvmctl gen cluster-host --unit signer
    systemctl enable --now mvm-signer
    ```

    `join` exits 0 once the replica holds the authorities; then its journal shows `issued the signer's own Node a host certificate` as the first member's did.

## Orch

For each member, the first included:

11. **On the member**, orch's key and request, made where the key stays:

    ```
    install -d -o root -g mvm-orchd -m 0750 /etc/mvmd/orch
    mvmctl orch csr --name <name> --dns <name> --ip <address> --key-out /etc/mvmd/orch/orch.key --csr-out /etc/mvmd/orch/orch.csr
    chown mvm-orchd:mvm-orchd /etc/mvmd/orch/orch.key
    ```

    It prints `mvmctl: wrote the key /etc/mvmd/orch/orch.key (0600) and the certificate request /etc/mvmd/orch/orch.csr for <name>`. Copy `orch.csr` to `<dir>/orch-<name>.csr`.
12. **On the workstation**, root issues it:

    ```
    mvmctl orch issue --admin <dir>/root.person --passphrase-file <pass> --csr <dir>/orch-<name>.csr --name <name> \
      --socket <dir>/signer.sock --out <dir>/orch-<name>.crt
    ```

    It prints `mvmctl: issued an orch certificate for <name>, serial <serial>, valid until <time>; wrote <dir>/orch-<name>.crt`.
13. **On the member**, orch's files, all mode 0644 and owned by root, then its flags and its start:

    | File | Content |
    |---|---|
    | `/etc/mvmd/orch/orch.crt` | `<dir>/orch-<name>.crt` followed by `<dir>/orch-ca.pem` |
    | `/etc/mvmd/orch/ca.crt` | `<dir>/authorities.pem` |
    | `/etc/mvmd/orch/host-ca.crt` | `<dir>/host-ca.pem` |
    | `/etc/mvmd/orch/revocation.pub` | `<dir>/revocation.pub` |
    | `/etc/mvmd/orch/recovery.pub` | `<dir>/recovery.pub` |

    ```
    mvmctl gen cluster-host --unit orchd
    systemctl enable --now mvm-orchd
    ```

    Orch is one static cluster of every member of the cluster file, so the first member's orch waits for a second before it answers: etcd needs a majority.
14. **Once two members run**, orch answers root on each of them:

    ```
    mvmctl host pending --orch-url https://<address>:7500 --orch-ca <dir>/orch-ca.pem --identity <dir>/root.person --passphrase-file <pass>
    ```

    It prints the heading `HOST CODE ADDRESS FIRST SEEN HARDWARE` and no row. Every `mvmctl` command that talks to orch below takes those four flags, `--orch-url`, `--orch-ca`, `--identity` and `--passphrase-file`, left out for brevity; any member's address serves.

## The hosts

For each member:

15. **On the workstation**, an enrollment key for it:

    ```
    mvmctl enroll-key create --ttl 24h
    ```

    It prints `id`, `expires` and `secret` lines and `The secret is shown once; orch keeps only its hash.` A key enrolls one host, within its time.
16. **On the member**, hostd's files, its flags, and the start of mvmd and hostd:

    ```
    install -d -m 0700 /etc/mvmd/hostd
    install -m 0600 /dev/stdin /etc/mvmd/hostd/enroll.key <<< '<secret>'
    install -m 0644 /var/lib/mvm-signer-setup/revocation.pub /etc/mvmd/hostd/revocation.pub
    test -s /var/lib/mvm-signer/node/tls.crt
    mvmctl gen cluster-host --unit hostd --orch-ca-sha256 <orch-ca-sha256>
    systemctl enable --now mvmd mvm-hostd
    ```

    On a member other than the first, copy `<dir>/revocation.pub` to `/etc/mvmd/hostd/revocation.pub` instead. `test -s` succeeds once the member's signer has issued its host the pair hostd serves (steps 3 and 10). `gen cluster-host` prints `wrote /etc/mvmd/mvm-hostd.env` and `wrote /etc/mvmd/hostd/host.json`. hostd serves the signer's pair with `--signer-pair`, reads it again when the signer renews it (ADR 0091 item 4), enrolls with the member's own orch under the member's name, and starts `sluice`; `systemctl is-active sluice` prints `active`. `journalctl -u mvm-hostd` shows `mvm-hostd: host <name> waits for admission, pairing code <code>`.
17. **On the workstation**, admit it with the code its journal shows, in the cluster file's region and with its labels:

    ```
    mvmctl host admit <name> --code <code> --region <region> --label <key>=<value>
    ```

    It prints `mvmctl: admitted host <name> in region <region>`, and the member's hostd logs that it was admitted. The admission spends the key: remove `/etc/mvmd/hostd/enroll.key` and the secret.

## Check the cluster

- `mvmctl host list` prints the heading `HOST REGION ADDRESS MACHINE PREFIX LAST SEEN LABELS` and a row per member, whose `LAST SEEN` is a time and not `never` once its first report reaches orch.
- Each member's host API serves the pair its own signer issued, which root reaches with the host authority alone: `mvmctl microvm list --identity <dir>/root.person --passphrase-file <pass> --host-ca <dir>/host-ca.pem --endpoint <address>:7443 --server-name <name>` prints an empty list.
- Each member keeps its Machines off the LAN: `nft list chain inet naru forward` shows the rule `a Machine to a forbidden prefix` ([install.md](./install.md) §Keep Machines off the host's LAN).
- The cluster has three etcd members: with any one member stopped, `mvmctl host list` against either of the others still answers.

Hosts that run `mvm-proxy`, and the LAN addresses exposures use, are set up as [proxy-hosts.md](./proxy-hosts.md) says, which edits the flags this page wrote.

Then stop the SSH forward of step 6. Keep `<dir>`: root's person file, the recovery key and `recovery.pub` are what [naru/recover-the-control-plane.md](./naru/recover-the-control-plane.md) starts from.

## A host that runs Machines alone

A host that runs only `mvmd`, `mvm-hostd` and `sluice`, with no signer and no orch member, joins the cluster with an enrollment key and its pairing code and holds no pair before its admission: its host API refuses every handshake until then, and afterwards serves the certificate the admission had the first member's signer issue for the host's own key ([ADR 0092](../architecture/adr/0092-a-package-host-that-runs-no-signer-holds-no-pair-before-its-admission-and-serves-the-certificate-its-admission-had-the-signer-issue-from-the-next-handshake-on.md)). It is listed under `hosts` in the cluster file ([cluster-input.md](./cluster-input.md) §4), provisioned as it says without the `mvm-signer` and `mvm-orchd` packages, and joins after the cluster of "Check the cluster" answers. `<name>` and `<address>` are its entry's. Steps 18 and 21 run on the workstation, with the files of "Root's person file and the signer from the workstation".

18. **An enrollment key** for it:

    ```
    mvmctl enroll-key create --ttl 24h
    ```

    It prints `id`, `expires` and `secret` lines and `The secret is shown once; orch keeps only its hash.`
19. **On the host**, hostd's files, with `<dir>/revocation.pub` copied to `/etc/mvmd/hostd/revocation.pub` and `<dir>/authorities.pem` to `/etc/mvmd/hostd/client-ca.crt`, both mode 0644, then its flags:

    ```
    install -d -m 0700 /etc/mvmd/hostd
    install -m 0600 /dev/stdin /etc/mvmd/hostd/enroll.key <<< '<secret>'
    mvmctl gen cluster-host --unit hostd --orch-ca-sha256 <orch-ca-sha256>
    ```

    It prints `wrote /etc/mvmd/mvm-hostd.env` and `wrote /etc/mvmd/hostd/host.json`. The flags carry `--admitted-pair` and no `--cert` or `--key`, enroll with the first member's orch under the host's name, and read the revocation list from orch.
20. **Start** mvmd and hostd:

    ```
    systemctl enable --now mvmd mvm-hostd
    systemctl is-active sluice
    ```

    `is-active` prints `active`, and `journalctl -u mvm-hostd` shows `mvm-hostd: host <name> waits for admission, pairing code <code>`. Until step 21 a client that dials `<address>:7443` is refused at the handshake.
21. **Admit it** with that code, in the region and with the labels the cluster file gives:

    ```
    mvmctl host admit <name> --code <code> --region <region> --label <key>=<value>
    ```

    It prints `mvmctl: admitted host <name> in region <region>`, and hostd logs `admitted`. The admission spends the key: remove `/etc/mvmd/hostd/enroll.key` and the secret.
22. **Check** that the host serves the signer's pair, which root reaches with the host authority alone:

    ```
    mvmctl microvm list --identity <dir>/root.person --passphrase-file <pass> --host-ca <dir>/host-ca.pem --endpoint <address>:7443 --server-name <name>
    ```

    It prints an empty list, and `mvmctl host list` has a row for the host whose `LAST SEEN` is a time. (read: the fleet scenarios, which run on KVM, give such hosts the same flags and the same steps, with the harness in the operator's place; this procedure was not run on a host by hand.)

## Starting over

The bootstrap writes state a second run does not overwrite: a signer that holds authorities refuses `init` and `join`, and an etcd member keeps its data directory. To start the new cluster again from nothing (no Machine runs yet), on every member:

```
systemctl disable --now mvm-hostd mvmd sluice mvm-orchd mvm-signer
rm -rf /var/lib/mvm-signer /var/lib/mvm-signer-setup /var/lib/mvm-orchd /var/lib/mvm-hostd /etc/mvmd/signer /etc/mvmd/orch /etc/mvmd/hostd /etc/mvmd/mvm-*.env
```

and on the workstation remove `<dir>`'s files from step 5 on, then begin again at step 1. (read)
