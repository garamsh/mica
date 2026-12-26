# Moving from v0.1.x to MICA

How the operator moves a host or a cluster that runs v0.1.x, published under the names `mvmd`, `mvmctl` and `mvm-*`, to a release under the name MICA, and what is lost on the way ([ADR 0212](../architecture/adr/0212-the-project-is-mica-its-daemon-micad-and-its-command-mica-with-no-alias-of-an-earlier-name-and-a-node-of-v0-1-x-is-emptied-and-installed-again-amending-adr-0188-item-7.md)).

It is not an upgrade. No program of a MICA release reads a name, a file or a format of v0.1.x, so a node is emptied, the old packages or chart are removed, and the new ones are installed as on a new node.

Checked by reading the code at tag `v0.1.2` (c6d22d6946c051c80cd5f2667a17ed6b3fa1f46d) and the tree this document came with. The Helm steps of §A cluster were run with Helm v4.3.0 on an API server of Kubernetes 1.36.2 from envtest, which runs no node. No step was run on a host, a k3s node or a Talos node; what rests on reading alone says "read".

## Contents
- What is lost and what is kept
- Before the move
- A cluster
- A k3s or kubeadm node
- A Talos node
- A single host
- What callers change
- Going back

## What is lost and what is kept

### A running Sandbox

Nothing inside a computer carries over. All of it is in the virtual machine or in files only its v0.1.x daemon reads.

| Data | Carried over | Why |
|---|---|---|
| Memory, processes, open terminals and connections | no | the virtual machine ends with its Pod |
| Files written in a container, `/home` and `/tmp` included | no | they are on the virtual machine's root disk, which is deleted with it |
| Files in an `emptyDir` | no | it is on the same root disk, or in the guest's memory with `medium: Memory` (`podVolumes` in `host/internal/node/podlayout.go`) |
| Files under the mount path of a PersistentVolumeClaim | no | v0.1.x ignores a claim in a virtual machine: the program wrote to the root disk, and the claim holds none of it. After the move the claim is mounted, empty of that work, and what is written to it then outlives the Pod ([persistent-volumes.md](./persistent-volumes.md)) |
| What a plugin's service keeps, such as Docker's images and containers | no | the same root disk |
| The container's image | yes | it is in its registry, and is pulled and converted again |

### The rest

| Data | Carried over | Why |
|---|---|---|
| Saved virtual machines: Suspended Sandboxes, those asleep on disk, `SandboxSnapshot`s, template snapshots | no | their artifact type is `application/vnd.garam.mvmd.snapshot.v1`, and `daemon/internal/snapshotstore/` reads only `application/vnd.garam.mica.snapshot.v1` |
| A node's records, disks, image cache and plugin cache | no | they are under `/var/lib/mvmd`, in `mvmd.db` and in directories named for the old handlers and node agent; the new programs look for `micad.db`, `mica-light/`, `mica-computer/` and `mica-node/` |
| Workspace plugins | no | their artifact type is `application/vnd.garam.mvmd.plugin.v1`, which the new node agent refuses. The default ones are published again under `registry.garam.sh/mica/plugins`; build and push your own again |
| `EgressPolicy`, `EgressRoute` and `TrustPolicy` objects | yes | their group `sandbox.garam.sh` keeps its name, and the chart keeps its CRDs on uninstall |
| `SandboxTemplate` and `SandboxWarmPool` objects | yes, after an edit | they name a RuntimeClass and may name plugins (§What callers change) |
| Secrets of the gateway's namespace: its key, the routes' keys | no | the namespace `mvmd-gateway` is the old chart's, and the uninstall deletes it |
| Secrets of the release's namespace, such as the node API's TLS pair | they stay in the old namespace | copy them to the new one |
| The gateway's own state on a node, `/var/lib/sluice/state` | yes | it is sluice's, whose name did not change |
| Metrics and dashboards | no | every metric begins `mica_` where it began `mvmd_`, so a query, a dashboard or an alert needs the new name |

## Before the move

1. **Take the work out of each Sandbox.** Push it to a repository or copy it out, for example `kubectl exec <pod> -- tar -C <directory> -cf - . > work.tar` where the image has `tar`. Suspending is not a way to keep it: a saved virtual machine is lost too. Resume a Suspended Sandbox whose work you need while v0.1.x still runs.
2. **Copy the Secrets you made** in `mvmd-gateway` and in the release's namespace to a safe place: the gateway's key, each `EgressRoute`'s key, the events and token broker Secrets and the node API's TLS pair. Making new keys instead is as good.
3. **Write the new values** (§A cluster, step 5) and check the new release's files and images ([cluster-install.md](./cluster-install.md) §The release's bundle). A release of v0.1.x was signed as `https://github.com/garamsh/mvmd/.github/workflows/release.yml@refs/tags/<tag>`, and one of MICA as `https://github.com/garamsh/mica/...`.

## A cluster

The whole cluster moves at once. The two charts cannot run side by side: both make agent-sandbox's controller and its namespace, and Helm refuses the second install, naming `agent-sandbox-system` (run). `mica cluster upgrade-check`, `suspend-node` and `resume-node` are not for this move: they read only the new names. New computers cannot be made from step 1 until step 6 ends.

1. **Stop what makes Sandboxes**, such as garam's connector, then delete them while v0.1.x still runs: the `SandboxClaim`s, the `SandboxWarmPool`s you will make again, the `Sandbox`es of the RuntimeClasses `mvmd-light` and `mvmd-computer`, and every `SandboxSnapshot`. Wait until none is left:

   ```
   kubectl get sandboxclaims,sandboxwarmpools,sandboxes,sandboxsnapshots --all-namespaces
   kubectl get pods --all-namespaces -o jsonpath='{range .items[?(@.spec.runtimeClassName)]}{.spec.runtimeClassName} {.metadata.namespace}/{.metadata.name}{"\n"}{end}'
   ```

   A `SandboxSnapshot` has to go now. Its finalizer is taken off by the node agent that serves its handler, and the new one serves no `mvmd-light`: it logs that and leaves the object `Terminating` (`release` in `host/internal/node/snapshot.go`). For one left behind, take the finalizer off by hand: `kubectl -n <namespace> patch sandboxsnapshot <name> --type merge -p '{"metadata":{"finalizers":null}}'`.
2. **Uninstall the old chart**: `helm uninstall mvmd --namespace mvmd-system`, with your release's name and namespace. It deletes the RuntimeClasses, the webhooks, the node agent, the gateway and the namespaces `mvmd-gateway` and `agent-sandbox-system`, and keeps the four CRDs of `sandbox.garam.sh` and agent-sandbox's four (run). Wait until both namespaces are gone.

   A virtual machine that still runs is ended by its supervisor when the node's fencing deadline passes, 5 minutes after the node agent last renewed it by default. (read)
3. **Give the kept CRDs to the new release.** Helm refuses to install over an object another release owns, "invalid ownership metadata" (run). With `mica` and `mica-system` as the new release's name and namespace:

   ```
   for crd in egresspolicies egressroutes sandboxsnapshots trustpolicies; do
     kubectl annotate crd "$crd.sandbox.garam.sh" --overwrite \
       meta.helm.sh/release-name=mica meta.helm.sh/release-namespace=mica-system
   done
   ```

   The objects of these kinds stay (run with a `TrustPolicy`). Deleting the CRDs instead also works and deletes those objects.
4. **Move each node**: §A k3s or kubeadm node, or §A Talos node. Then change its label, and its taint where you set one:

   ```
   kubectl label node <node> mvmd.garam.sh/node- mica.garam.sh/node=true
   kubectl annotate node <node> mvmd.garam.sh/vmms- mvmd.garam.sh/cordoned-for-reboot-
   ```

   The conditions `mvmd.garam.sh/NodeReady`, `ReleaseWindow` and `ShimCurrent` stay on the Node as they last were. Nothing of the new release reads them.
5. **Write the values.** Start from your old ones and change each of these that you set:

   | Value | Was | Is |
   |---|---|---|
   | `nodeSelector`, `tolerations` | `mvmd.garam.sh/...` | `mica.garam.sh/...` |
   | the keys of `node.handlers` and `runtimeClassCapabilities`, and `controller.runtimeClasses` | `mvmd-light`, `mvmd-computer` | `mica-light`, `mica-computer` |
   | `node.handlers.<handler>.config.network.name` | `mvl`, `mvc` | `mcl`, `mcc` |
   | `node.stateDir` | `/var/lib/mvmd` | `/var/lib/mica` |
   | `node.image.repository`, `controller.image.repository` | `registry.garam.sh/mvmd/mvm-node`, `.../mvm-controller` | `registry.garam.sh/mica/mica-node`, `.../mica-controller` |
   | `gateway.namespace` | `mvmd-gateway` | `mica-gateway` |

6. **Install the new chart** as [cluster-install.md](./cluster-install.md) §Install says. It refuses while a labelled node reports no `mica-light` and `mica-computer`. Then make the Secrets again in `mica-gateway` and `mica-system`. A release that reads `ModelProvider` reads no `EgressRoute`: write a `ModelProvider` for each model route ([cluster-install.md](./cluster-install.md) §Moving from EgressRoute to ModelProvider).
7. **Change the `TrustPolicy`** where it names our release workflow: the identity is `garamsh/mica` in place of `garamsh/mvmd`. With `requireSignature` on, our new plugins are refused until it does.
8. **Change the callers** (§What callers change) and start them again.

## A k3s or kubeadm node

Do steps 1 to 3 of §A cluster first.

1. Drain the node's other Pods if it runs any: `kubectl drain <node> --ignore-daemonsets`.
2. Remove the package with its configuration: `sudo apt purge mvmd-node`, or `sudo dnf remove mvmd-node`. Check that `/etc/containerd/conf.d/20-mvmd.toml` is gone, and delete it if a change of yours kept it: containerd would go on naming a shim that is not there.
3. Remove the old repository: `/etc/apt/sources.list.d/mvmd.sources` and `/usr/share/keyrings/mvmd.gpg`, or `/etc/yum.repos.d/mvmd.repo`. Add the new one and install `mica-node` ([kubernetes-node.md](./kubernetes-node.md) §Debian 13 with kubeadm).
4. On k3s, copy the new package's template over the old: `sudo cp /usr/share/mica-node/k3s/config-v3.toml.tmpl /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl`. In a template of your own, replace the two `mvmd-*` tables with the two `mica-*` ones.
5. Rename `/etc/modules-load.d/mvmd.conf` to `mica.conf`, if you made it.
6. **Reboot the node.** That ends what could be left of v0.1.x and nothing else removes: the network devices `mvld*`, `mvls*`, `mvcd*` and `mvcs*`, the nftables tables `mvld` and `mvcd`, the cgroups and `/run/mvmd`. Both releases take the prefixes `10.77.0.0/24` and `10.77.1.0/24` by default, so a device left behind could take a new computer's packets. (read)
7. Delete the old state, which nothing reads: `sudo rm -rf /var/lib/mvmd`, or the directories `mvmd-light`, `mvmd-computer` and `mvm-node` of the `node.stateDir` you set.
8. `kubectl uncordon <node>`, and check that it reports the new handlers: `kubectl get node <node> -o jsonpath='{.status.runtimeHandlers[*].name}'`.

## A Talos node

Do steps 1 to 3 of §A cluster first.

1. Build an installer with the extension `mica-shim`, from `registry.garam.sh/mica/talos/mica-shim:<tag>`, in place of `mvmd-shim`, beside the other extensions the node has ([kubernetes-node.md](./kubernetes-node.md) §Talos).
2. `talosctl upgrade --nodes <node> --image <installer>`, one node at a time. It reboots the node, which clears the devices, tables and cgroups step 6 of the section above names.
3. Where the state is on a user volume, either keep the volume and its path as `node.stateDir`, or make a new one. A kept volume is safe: the new programs use directories of other names in it. The old directories `mvmd-light`, `mvmd-computer` and `mvm-node` still fill it, so delete them, from a Pod that mounts the path as a `hostPath`, since the node has no shell. (read)

   Our test cluster's values name `/var/mnt/mica-state` (`deploy/helm/mica/ci/test-cluster-values.yaml`), where v0.1.x had `/var/mnt/mvmd-state`: that path needs a new user volume, or the old path in the values.
4. Check the handlers as step 8 of the section above does.

## A single host

1. Have the client delete its Machines, disks and snapshots, and stop it. Take out of them first what you need.
2. Copy `/etc/mvmd/mvmd.json.tmpl` aside. Remove the packages: `sudo apt purge mvmd mvm-vmm-firecracker mvm-vmm-cloud-hypervisor mvm-guest mvmctl`, with `dnf remove`, or with `pacman -Rn`, naming those the host has. The removal stops the daemon and leaves a Machine that runs.
3. **Reboot.** It ends such a Machine, unmounts `/var/lib/mvmd/images`, and clears the network devices `mvmd*` and `mvms*`, the nftables table `mvmd` and the cgroups. (read)
4. Delete what is left: `sudo rm -rf /var/lib/mvmd /etc/mvmd`, any drop-in in `/etc/systemd/system/mvmd.service.d`, and the old repository as step 3 of §A k3s or kubeadm node names it.
5. Install MICA and write `/etc/mica/micad.json.tmpl` from the new example ([install.md](./install.md) §Install the packages). Carry over your network prefixes, resolvers, UID range and registry settings by hand. Do not copy the old file: its paths, cgroups and converter name are those of v0.1.x.
6. Point the client at `/run/mica/micad.sock`, and give it the new Go module, `github.com/garamsh/mica/lib/runtimeapi`: the gRPC package's name changed too, so a client of v0.1.x reaches no method of the new daemon.

## What callers change

A program that makes Sandboxes or calls a node, such as garam's connector, has to change each of these it uses.

| What | Was | Is |
|---|---|---|
| `runtimeClassName` of a Sandbox, template or warm pool | `mvmd-light`, `mvmd-computer` | `mica-light`, `mica-computer` |
| References in `sandbox.garam.sh/plugins` | `registry.garam.sh/mvmd/plugins/...` | `registry.garam.sh/mica/plugins/...`, with the new digest |
| Labels, annotations and conditions of the project's own group | `mvmd.garam.sh/...` | `mica.garam.sh/...` |
| The gateway's ServiceAccount, which a token broker checks | `system:serviceaccount:mvmd-gateway:sluice` | `system:serviceaccount:mica-gateway:sluice` |
| The namespace a broker's CA ConfigMap is written to | `mvmd-gateway` | `mica-gateway` |
| Go modules and the runtime API's gRPC package | `github.com/garamsh/mvmd/...`, `mvmd.runtime.v1alpha2` | `github.com/garamsh/mica/...`, `mica.runtime.v1alpha2` |

Unchanged: everything named `sandbox.garam.sh`, the node API's paths and port, and `agents.x-k8s.io`.

## Going back

v0.1.2 stays in the store and the registry under its old names. Going back is this move in the other direction, with the same losses: uninstall `mica`, give the CRDs back to the release `mvmd`, put the old package or extension on each node and install the old chart.
