# Upgrading MICA on a Kubernetes cluster

How the operator upgrades MICA on a cluster they run: the order and the window it keeps, the check before anything is replaced, the chart, each node's shim with its workspaces kept across a reboot, and going back ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 6, [ADR 0188](../architecture/adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mica-checks-upgrades-and-suspends-a-rebooting-node.md)). The upgrade is the operator's to run; MICA gives the order, the check and the window. A cluster that runs v0.1.x is not upgraded but moved: [move-from-v0-1.md](./move-from-v0-1.md). Installing is [cluster-install.md](./cluster-install.md), and upgrading MICA on a host outside Kubernetes is [upgrade.md](./upgrade.md).

Checked by running the steps on a real node and by reading `deploy/helm/mica/`, `mica/internal/cluster/` and `mica/internal/command/cluster.go`, whose tests run the check and the suspension against fake clusters. `make test-kubernetes-upgrade` (`e2e/kubernetes/upgrade_test.go`), a part of every full CI run, installs the release before on a k3s node and takes §Check before replacing anything, §Upgrade the chart, §Upgrade each node and §Going back from it to the tree and back, then to the tree again, in the classes `mica-light` and `mica-computer`. It was first run from v0.4.2. What it holds is stated where it is said below, as "run in CI". Not run there: more than one node, Talos, a dnf node, a reboot, Argo CD, the steps for v0.3.3 or earlier and from `EgressRoute`, template snapshots and warm pools, and a release that carries no VMM of the one before. §A node that reboots was first run on a real Talos cluster on 2026-12-22: the VM was saved and not restored, because the release's guest kernel had changed, which [ADR 0209](../architecture/adr/0209-a-restore-needs-no-kernel-of-the-node-and-a-machine-whose-recorded-kernel-is-gone-boots-the-nodes-default-at-its-next-start-amending-adr-0045-item-4.md) ends. It was run again on v0.1.2, with what it showed stated there (garamsh/mica#868); the rehearsal was garamsh/mica#1119.

## Contents
- The order and the window
- Check before replacing anything
- Upgrade the chart
- Upgrade each node
- A node that reboots
- Going back

## The order and the window

| Step | What it replaces | How |
|---|---|---|
| 1 | MICA's CRDs | the chart, which applies them first |
| 2 | `mica-controller` and its admission webhook | the chart |
| 3 | the egress gateway | the chart |
| 4 | each node's agent, then its shim | the chart rolls the node agent one node at a time; the shim is the node's (§Upgrade each node) |

A node agent and a shim of the previous minor release work with the controller and chart of the current one, so the nodes upgrade one at a time and a cluster runs two minors while they do. Run in CI: under the new controller, first the old node agent and shim and then the new node agent with the old shim start a Sandbox, suspend and resume it, and put it to sleep on the node's disk and wake it. The egress gateway's table is the exception across the change from `EgressRoute` to `ModelProvider` ([cluster-install.md](./cluster-install.md) §Moving from EgressRoute to ModelProvider). Outside that window the node agent refuses new containers, keeps every VM it runs, and writes the Node condition `mica.garam.sh/ReleaseWindow` `False` with a reason (`ControllerOutsideWindow`, `ShimOutsideWindow`) and a message naming the node agent's, the shim's and the controller's releases. A program built from a checkout carries no release and is not checked.

A snapshot taken under the previous minor, of a Suspended Sandbox, a VM asleep on the node's disk or a `SandboxSnapshot`, is restored under the current one only while these are as they were:

| What | A change means |
|---|---|
| the VMM's version, `version` in `/usr/lib/mica/vmm/<firecracker or cloud_hypervisor>/vmm.json` of the release's `mica-node` image, where the version before is not under its `restores` | the snapshot is refused, "was made by ..."; `upgrade-check` warns of it |
| the node's CPU model | the same refusal |

The host's kernel is not checked. Firecracker calls a restore under another host kernel unstable and neither VMM says which pairs work, so after changing a node's kernel expect that a saved VM may fail to restore or run wrong, and copy out what cannot be lost before it.

The guest kernel may change: a restored VM runs the kernel it was saved with, and boots the node's at its next cold start. The chart's upgrade replaces the VMM's binary and the node agent that restores, so `upgrade-check` compares the two releases' VMM versions before it (§Check before replacing anything). A release that moves a VMM carries the versions that every release of the minor before it and the earlier patch releases of its own minor booted, and restores each saved VM with the version that saved it ([ADR 0234](../architecture/adr/0234-a-release-ships-the-vmm-versions-the-one-before-booted-and-restores-a-saved-vm-in-the-version-that-saved-it-amending-adr-0211-items-3-4-5-and-8.md)), so the upgrade keeps them. Run in CI: a Suspended Sandbox, one asleep on the node's disk and a `SandboxSnapshot` of the release before, whose Cloud Hypervisor is another version, each come back with their memory, their files in the claim and those outside it. It leaves out a version with a known vulnerability a guest could leave the VMM by: its release notes say that the VMs saved by it are not restored, and that each VM running in it is to be started again. A VM restored or running in a carried version runs in the old VMM until it is started again, and the release after may not carry it, which its `upgrade-check` says. Where the target does not carry the version, no memory saved by it is restored after the upgrade, and neither is a VM started in it and suspended after: its snapshot is of the VMM it runs in ([ADR 0211](../architecture/adr/0211-a-snapshot-records-the-version-of-the-vmm-its-machine-runs-in-and-upgrade-check-warns-of-the-saved-vms-a-releases-vmm-does-not-restore-amending-adr-0167-items-1-and-4-and-adr-0188-items-8-and-9.md)). The node agent does not put such a VM to sleep on the disk, and marks its Sandbox with the condition `mica.garam.sh/VMMReplaced` until the VM is started again.

## Check before replacing anything

Run, from a machine with the `mica` package and your kubeconfig:

```
mica cluster upgrade-check --to <tag> [--kubeconfig <file>] [--context <name>]
```

It reads the cluster and prints the steps in the order above, each with the release it runs now: the CRDs and the gateway by their `app.kubernetes.io/version` label, `mica-controller` by the `mica.garam.sh/controller-release` annotation it writes on its RuntimeClasses, each node agent by its Pod's label and each shim by the node's `mica.garam.sh/ReleaseWindow` condition. It replaces nothing. It exits 1, listing each reason, where:

- a later step already runs a newer release than an earlier one;
- a node agent is more than one minor behind `<tag>`, so it would fall out of the new controller's window: upgrade it within one minor first;
- a node's window condition is `False`;
- a release cannot be read, as on a cluster installed by a chart from before the check, which carries none of the labels: upgrade that chart once, and the check reads the next;
- `<tag>` is older than the CRDs: going back is §Going back, which this check does not cover.

It also warns, without changing its exit code, of what the upgrade does to saved VMs. Run the `mica` of `<tag>`: each knows only its own release's VMMs, and another says it cannot tell.

| The warning | What to do |
|---|---|
| a handler "runs `<VMM>` `<version>` and `<tag>` ships `<version>`" or "restores VMs `<VMM>` `<version>` saved and `<tag>` does not", with the VMs saved on the node: Suspended Sandboxes, VMs asleep on disk, `SandboxSnapshot`s | Before the upgrade, run each Sandbox named and copy its work out of it, unless it keeps it in a volume claim, which v0.2.0 and earlier do not mount ([persistent-volumes.md](./persistent-volumes.md)), and do the same for the running ones of a node that reboots. After it, a Suspended Sandbox boots cold once its annotation `sandbox.garam.sh/suspend-snapshot` is taken off, a Sandbox asleep on disk, a warm pool's too, boots cold once its Pod is deleted (`kubectl delete pod`), since each wake is refused until then and its next Pod does not take that memory, and a `SandboxSnapshot` has to be taken again. A Sandbox annotated `sandbox.garam.sh/from-snapshot` is restored in each Pod from the `SandboxSnapshot` named, and the annotation does not change once the Sandbox is created: delete that Sandbox and create one without it. |
| "cannot tell", with why | Where a handler has not named its VMM, its micad does not answer the node agent, or did so less than 5 minutes ago: read the node agent's log, and run the check again. On a node whose node agent is from before the check, which writes no `mica.garam.sh/vmms` annotation, compare `version` and `restores` in `/usr/lib/mica/vmm/<firecracker or cloud_hypervisor>/vmm.json` of the two releases' `mica-node` images. Where the target lists a version of the current one under neither, the row above applies. Where a list was refused, run it with a kubeconfig that may list Pods, Sandboxes and `SandboxSnapshot`s in every namespace. |

A node whose OS is Talos is marked `(rebooting)`, with the note to suspend it first (§A node that reboots).

## Upgrade the chart

Check the new release's chart and images as [cluster-install.md](./cluster-install.md) §The release's bundle says, then upgrade with your values:

```
helm upgrade mica oci://registry.garam.sh/mica/charts/mica --version <version> \
  --namespace mica-system --values <your values>
```

**From a release that reads `EgressRoute`:** first do steps 1 to 3 of [cluster-install.md](./cluster-install.md) §Moving from EgressRoute to ModelProvider; under Argo CD with pruning, skipping step 1 deletes every `EgressRoute`.

**From v0.3.3 or earlier:** the supervisor of those releases locks about 76 MiB of the Pod's memory limit, and a suspend of a VM that has used most of its memory can end in the kernel killing it, which loses its memory ([#1420](https://github.com/garamsh/mica/issues/1420)); `mica-computer` is the class seen to do so. A VM keeps the supervisor it started with, so after the upgrade a suspend of such a VM can be refused for want of room. The refusal leaves the VM running at the micad API; on Kubernetes the Pod then ends, after three failed attempts or the grace period of the Pod ([ADR 0202](../architecture/adr/0202-a-suspend-that-keeps-failing-ends-its-pod-without-its-memory-after-three-attempts-or-its-grace-period-a-suspends-take-runs-on-a-bound-of-its-own-and-a-pass-keeps-a-just-finished-suspends-snapshot-for-a-grace-amending-adr-0187-items-2-4-and-8.md)), without its memory, with a `SuspendMemoryNotKept` event that carries the reason. So after the upgrade, recreate every Pod started before it, after saving its work, **before** you suspend it or run `mica cluster suspend`. The RuntimeClasses' overhead is unchanged.

**From v0.4.2 or earlier:** every workspace goes out through the egress gateway, which is always installed ([ADR 0260](../architecture/adr/0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md)). Before the upgrade:

- The node ports of `sandbox.garam.sh/wake-ports` are chosen from `node.wakePortRange`, `30000-32767` by default. Where a Pod names one outside it, change the Pod's or set the range.
- Take `gateway.enabled` out of your values. The chart refuses it, `true` as well. It also refuses the values of the release before by `--reuse-values`, which hold it: use `--values`, or `--reset-then-reuse-values`.
- A workspace that used no gateway, with `gateway.enabled: false` or no `gateway.listenAddress`, reaches what its `EgressPolicy` allows from the upgrade on, and nothing without one. To have one reach nothing, name no policy for it.
- If you made the Secret `sluice-keys` and want the gateway to go on using it, set `gateway.keySecretName: sluice-keys`, which was the default. Without it each gateway makes a key of its own, and the providers' keys are sealed to it with nothing for you to do.
- If your nodes have to reach a `10.77.255.1` that is not theirs, or a handler's `network.ipv4_prefix` holds it, set `gateway.listenAddress` to an address that is neither. An address you set before stays as it is.
- No setting opens a way past the gateway any more ([ADR 0262](../architecture/adr/0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)), and the chart refuses each that did, naming it:
  - `gateway.transparent.tcpPort: 0`: take it out, or name a port.
  - a `gateway.image.tag` before `v0.1.0-dev.8`, or one it cannot read as a release: take it out for the release the chart pins.
  - `network.no_masquerade` and `network.allow_prefixes` in `node.handlers.<name>.config`: take them out. Name a destination of yours that workspaces reached so in `node.egressInternal`, as `name:port`, and in the `hosts` of each `EgressPolicy` that needs it. Only TCP is carried.
- A program of your own that calls a micad of the cluster with an egress rule in a network policy is refused, with where to allow the destination instead. MICA's own programs send none.

Run in CI from the release before, with the Secret named.

**From v0.5.0-dev.1 or earlier:** an `EgressPolicy` whose `hosts` hold an IPv4 address with its port reached no host. From the upgrade on, its `hosts` take effect, each of them.

**From v0.5.0-dev.2 or earlier:** the Computer and Driver contracts and their devices are `v1beta1`, and were `v1alpha1`. A client changes the paths, the subprotocol, the capability names and the protobuf packages it uses. A plugin built for `v1alpha1` is applied without its devices, and one whose device the list turns on is `Failed` with `DeviceRefused`: name the release's `display`, `sound` and `elements` in `sandbox.garam.sh/plugins`, and build your own drivers' plugins again.

**From a release without `node.nodeAPI.sessions`:** the DaemonSet's Pods get a new annotation, `checksum/sessions`, so its rollout runs once at this upgrade also where sessions stay off ([computer-sessions.md](./computer-sessions.md)).

The CRDs are templates of the chart, so Helm applies them before the controller, and an uninstall keeps them. The node agent's DaemonSet replaces one node's agent at a time (`maxUnavailable: 1`); a node agent's restart keeps the VMs of its node (run in CI: each runs on with its memory and its files). Each node then writes its window condition, and `upgrade-check --to <tag>` run again shows each step at the new release.

A node agent keys a template snapshot by what its VM depends on, so an upgrade can leave every snapshot without a key that names it: a new guest or default kernel does, and so does any upgrade from v0.3.0 or earlier. A Sandbox of an annotated `SandboxTemplate` then boots instead of restoring, until its node has made the template again, which the first such Sandbox there asks for. Making it costs a boot, the wait for its probes, a snapshot, a restore and a second snapshot, one template at a time, and a warm pool member created meanwhile boots and runs instead of waiting on the node's disk. The node agent removes each old snapshot once `--reclaim-after` (30 minutes) has passed and no waiting Sandbox is to be restored from it, with a `Reclaimed` event on the Node, so none is removed by hand; until then the disk holds it beside the new one.

## Upgrade each node

A VM keeps the shim and the VMM it started with; a new shim or VMM applies to the VMs started after it. So a VM that v0.3.3 or earlier restored under a CPU limit can hang until it is restored again or its Pod is replaced ([kubernetes-node.md](./kubernetes-node.md) §Kernels whose CPU limits a page fault escapes). The files of a Sandbox's volume claim are on the claim and outlive the VM: a Sandbox whose Pod is deleted after the upgrade has them in its next one (run in CI).

| Node | Shim upgrade | Reboots |
|---|---|---|
| Debian 13 with kubeadm or k3s | `sudo apt install --only-upgrade mica-node`, or `sudo dnf upgrade mica-node` on a dnf node, from the release's repositories ([kubernetes-node.md](./kubernetes-node.md) §Debian 13 with kubeadm) | no: the package runs no script and restarts nothing (run in CI with `apt-get install` of the file) |
| Talos | an installer of your Talos version that carries the release's extension `mica-shim-talos-extension-<tag>-linux-amd64.oci.tar`, pushed to a registry the node reaches and built with Talos's imager, then `talosctl upgrade` to it | yes: §A node that reboots |

On a node with `needrestart`, which Ubuntu Server has, apt itself may restart k3s or containerd after the package: the shims of the running VMs are in that service's control group and run the file that was replaced. The VMs run on (seen in CI on k3s). `sudo NEEDRESTART_SUSPEND=1 apt install …` keeps the service from restarting.

The repositories carry only releases that are not pre-releases. A kernel upgrade, or any reboot, of a Debian node is §A node that reboots too.

## A node that reboots

A reboot ends every VM on the node. Before it, suspend the node's workspaces so each VM is written to the node's disk and restored there afterwards ([ADR 0187](../architecture/adr/0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md)):

1. `mica cluster suspend-node <node> [--timeout 10m]` cordons the node, recording `mica.garam.sh/cordoned-for-reboot` on it, and sets each running Sandbox whose Pod of a MICA RuntimeClass runs there `Suspended`, marked `mica.garam.sh/suspended-for-node`. It waits until each Pod is gone and its Sandbox carries `sandbox.garam.sh/suspend-snapshot`, then prints that the node holds no running Sandbox. Before it suspends any, it gives `upgrade-check`'s warning for the release of its own `mica`, and names each Sandbox marked `mica.garam.sh/VMMReplaced`, whose VM is not restored once suspended. A warning does not stop it. It exits 1 naming each Sandbox that did not get there in time, with the node agent's last `SuspendSnapshotFailed` event. Run it again to wait again: a run again waits for every Sandbox it marked, and fails again for one whose VM was not kept, which boots afresh when resumed.
2. Reboot or upgrade the node with your own tool. `talosctl upgrade` uncordons the node itself when it ends (seen 2026-12-22), so new Pods can land on it before step 3 and take the room the suspended workspaces, which are pinned to the node, come back to. Run step 3 as soon as the upgrade ends, or cordon the node again with `kubectl cordon <node>` until you do: step 3 uncordons it.
3. `mica cluster resume-node <node> [--timeout 10m]` sets each marked Sandbox `Running` and uncordons the node only if `suspend-node` cordoned it; a node you cordoned before stays cordoned, and no Pod lands on it until you uncordon it. Each Sandbox's next Pod is pinned to the node, where its VM is restored. The command waits until each Sandbox's Pod runs and takes the mark off then. It exits 1 naming each Sandbox whose Pod does not run in time, with the Pod's last Warning event. Run it again to wait again for those. A Sandbox suspended before `suspend-node` ran stays `Suspended`.

Right after the reboot a restore can be refused once or twice before it goes through, so wait for the kubelet's retry rather than step in. Seen on v0.1.2 (garamsh/mica#868): the refusals said that there was no shim socket and that `the fencing deadline is unarmed`, the kubelet retried, and the restore then succeeded.

Neither command reboots, drains or upgrades anything.

## Going back

Within the window, going back is the previous release's chart: `helm rollback mica <revision>`, or `helm upgrade` to the previous version. No CRD version is removed within a minor, so every version the previous chart's objects are written in is still served. A node goes back by installing the previous `mica-node` version, or on Talos by upgrading to an installer with the previous extension, suspending it first as above. Where the releases boot different VMM versions, the previous one restores no VM saved in the newer VMM: the wake is refused and the snapshot is kept, and is restored after upgrading again. A suspended Sandbox boots cold on the previous release once its annotation `sandbox.garam.sh/suspend-snapshot` is taken off, losing that memory. Run in CI, by `helm rollback` and `apt-get install --allow-downgrades` of the package's file: the running VMs are kept, a VM saved in the VMM version both releases boot is restored, the wake of one saved in the newer Cloud Hypervisor is refused and its snapshot kept, for a Suspended Sandbox and one asleep on the disk, both are restored once upgraded again, and a Sandbox whose annotation is taken off boots cold with its claim's files. A snapshot written by the current release is not promised to be read by the previous one: the window promises only that a release reads the format of the previous minor's snapshots. A node agent from before the condition `mica.garam.sh/VMMReplaced` neither writes nor removes it, so one left on a Sandbox says nothing there, nor does `suspend-node`'s warning of it. What going back to v0.3.3 or earlier leaves of a VM that did not end in time is in [upgrade.md](./upgrade.md) §Going back.

Going back further than one minor is outside the window, and this document gives no steps for it.
