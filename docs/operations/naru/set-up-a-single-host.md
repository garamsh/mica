# Set up a single host

One command sets the host it runs on up as a single host: mvmd, the signer, the egress gateway and `mvm-hostd` serving the Machine API itself ([naru ADR 0146](../../architecture/naru/adr/0146-naru-hostd-serves-the-machine-api-itself-in-single-host-mode-with-its-records-in-a-file-and-its-callers-certificates-from-the-hosts-signer.md)), and a certificate for one caller of the Machine API. garam runs it once, as root, the first time it starts on a desktop. Why it does each step is [ADR 0089](../../architecture/adr/0089-mvmctl-setup-single-host-sets-a-host-up-as-a-single-host-in-one-run-that-is-safe-to-repeat-keeps-roots-person-file-on-the-host-and-tells-no-kvm-and-another-unmet-condition-apart.md).

Every behaviour below is `mvmctl/internal/singlehost`'s, and its tests run it over a file tree of their own with stand-ins for `install`, `runuser`, `mvm-signer init`, `systemctl`, `chown`, the signer and the Machine API. No run on a real host is recorded yet: PR #975 lists that run for a clean Debian or Ubuntu host.

## What it needs

- The packages `mvmctl`, `mvmd`, `mvm-guest`, `mvm-hostd`, `mvm-signer` and `mvm-egress` installed ([install.md](../install.md), steps 1 and 2), and the VMM mvmd's template names: with the template the mvmd package ships, `mvm-vmm-firecracker`, which `mvmd` depends on and whose `vmm.json` gives that template Firecracker's path and digest ([ADR 0090](../../architecture/adr/0090-each-vmm-ships-as-an-mvm-vmm-package-of-its-pinned-upstream-binary-and-licence-notices-whose-vmm-json-gives-mvmds-template-its-path-and-digest-amending-adr-0080-items-1-7-8-and-9-adr-0085-item-1-and-adr-0086-item-4.md)).
- Root. garam asks for it once, for example with `pkexec`.

## Run it

```
mvmctl setup single-host --user <login> [--caller garam] [--image-cache-gib 64] [--host-directory-root <dir>]
```

`--user` is the login the caller's files are given to, the user garam runs as. `--caller` is the caller's name, `garam` unless given. `--image-cache-gib` is the size of the image cache's file system where setup makes one. `--host-directory-root` is below.

## Give a Machine a directory of the host

A personal bot's workspace is a directory of the PC that the owner opens in an editor. Run setup once with `--host-directory-root <dir>`, the directory below which a Machine may be given one directory of the host:

```
mvmctl setup single-host --user <login> --host-directory-root /home/<login>/workspaces
```

It needs the `cloud-hypervisor` driver in `/etc/mvmd/mvmd.json.tmpl` (Firecracker has no virtio-fs; see [install.md](../install.md) for the change from the example template), the `virtiofsd` package, and an existing root that is not `/`. Setup puts `host_directory` in the template, restarts `mvmd` where that changed it, and refuses, changing nothing, a template of another driver or another root. Then create the Machine with the spec's `hostDirectory`:

```json
"hostDirectory": {"path": "/home/<login>/workspaces/bot", "mountPath": "/workspace"}
```

`path` must resolve, links followed, to a directory strictly below the root, no directory from the root down to its parent may be writable by a group or by others, and one Machine holds a directory at a time; a link put in the path after the Machine was created makes its start fail, and a file system mounted below the directory is not shared; the guest sees that directory and nothing else of the host, and what it writes there is yours on the host, whatever user it runs as. A Machine with a host directory has no snapshot. A host that is not a single host answers 422 on `spec.hostDirectory` ([mvmd ADR 0110](../../architecture/adr/0110-a-machine-on-a-single-host-has-one-host-directory-attached-through-a-virtiofsd-of-its-own-that-sees-only-that-directory.md)).

garam runs it as `pkexec /usr/bin/mvmctl setup single-host --user "$USER"`, reads the one line of JSON on standard output, and decides by the exit code:

| Exit code | `state` | What it means | What garam does |
|---|---|---|---|
| 0 | `ready` | The Machine API answers the caller | Uses the Machine API with the files the JSON names |
| 3 | `no-kvm` | The host has no `/dev/kvm`; nothing was changed | Goes on without mvmd |
| 4 | `host-unfit` | The host has KVM and misses another condition naru runs under; nothing was changed | Goes on without mvmd, and can show `missing` |
| 1 | `failed` | A step failed; `error` says which | Goes on without mvmd, and can show `error` |

`pkexec`'s own codes, 126 when the user dismisses the prompt and 127 when authorisation fails, come before any of these and carry no JSON. A command line `mvmctl` cannot parse exits 1 with no JSON either.

The JSON, one line, by state:

```
{"state":"ready","machineApi":"https://127.0.0.1:7600","zone":"garam.run","caller":"garam","certificate":"/var/lib/mvmctl/callers/garam/tls.crt","key":"/var/lib/mvmctl/callers/garam/tls.key","ca":"/var/lib/mvmctl/callers/garam/ca.crt","notAfter":"2027-03-11T07:00:00Z"}
{"state":"no-kvm","missing":[{"condition":"/dev/kvm (KVM with VT-x or AMD-V)","missing":"there is no /dev/kvm, and the CPU offers VT-x (vmx): load kvm_intel, on a kernel built with CONFIG_KVM_INTEL"}]}
{"state":"host-unfit","missing":[{"condition":"...","missing":"..."}]}
{"state":"failed","error":"..."}
```

`missing` lists every unmet condition, the ones [check-a-host.md](./check-a-host.md) explains. Standard error carries one line per step, each starting `mvmctl:`.

## The caller's files

| File | What it is |
|---|---|
| `/var/lib/mvmctl/callers/<caller>/tls.crt` | The caller's certificate, from the signer's operator authority, valid 90 days (`notAfter`) |
| `/var/lib/mvmctl/callers/<caller>/tls.key` | Its key, mode 0600 |
| `/var/lib/mvmctl/callers/<caller>/ca.crt` | The signer's host authority, which the Machine API's certificate chains to: the one authority to trust for `https://127.0.0.1:7600` |

The directory is mode 0700 and it and its files belong to `--user`. The Machine API's certificate names `localhost` and `127.0.0.1`. In the certificate's last 30 days garam renews it at `POST /machines/v1alpha1/renew` for a new key ([machines.md](../../architecture/naru/machines.md), Callers), or runs setup again, which then issues a new one.

## What it does

In this order, each step kept where it is done:

1. Checks the files of the packages above, naming a missing package.
2. Checks the conditions `mvmctl host check` reads. Without `/dev/kvm` it ends `no-kvm`; with another unmet, `host-unfit`. Where the image cache's is the one unmet, it puts the cache on fs-verity as `mvmctl host image-cache` does ([install.md](../install.md), step 6) and checks again.
3. Writes `/etc/mvmd/mvmd.json.tmpl` from `/usr/share/mvmd/mvmd.json.tmpl` where there is none, and keeps one that is there.
4. Writes `/etc/mvmd/mvm-signer.env`, `/etc/mvmd/mvm-hostd.env` and `/etc/systemd/system/mvm-hostd.service.d/single-host.conf`. Each opens with the line `# Written by mvmctl setup single-host (ADR 0089), which replaces this file each time it runs.`; a file of these names without it ends the run before anything is made: move it away to have setup write it. Writes `/etc/mvmd/hostd/host.json`, the host's region and labels hostd places each Machine by, with none, `{"labels":{}}`, where there is none, and keeps one that is there, so a region or a label the operator writes in it stays.
5. Makes the signer's authorities and root's person file in `/var/lib/mvmctl/single-host`: the passphrase, the recovery key encrypted under it and its public half, root's person file and the signer's revocation key, all root's, the directory 0700.
6. Reloads systemd, enables and starts `mvm-signer.service`, waits for the signer, then enables and starts `mvmd.service`, `mvm-egress.service` and `mvm-hostd.service`, restarting a unit whose file it wrote. hostd serves the Machine API on `127.0.0.1:7600` and the host API on `127.0.0.1:7443`.
7. Issues the caller's certificate where needed, and waits up to two minutes for the Machine API to list the caller's Machines with it. Where it does not, the run fails and `journalctl -u mvmd -u mvm-hostd` says why.

A host whose signer has authorities that setup did not make, with nothing in `/var/lib/mvmctl/single-host`, is refused: it was set up by hand, and [install.md](../install.md) is its guide.

## What it does not do

- It installs and starts no `mvm-proxy`, so a Machine's services are not reached from outside the host.
- It places no gateway key, so the host takes no secret until the operator places one in `/var/lib/mvm-egress/keys` ([egress-gateway.md](../egress-gateway.md) §The gateway key).
- `/var/lib/mvmctl/single-host` holds root of the host's signer, with the passphrase beside it: keep it out of backups that others can read.
