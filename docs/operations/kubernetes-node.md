# Preparing a Kubernetes node for MICA

What the operator puts on each node of their cluster before MICA's RuntimeClasses run there: the node's requirements, the shim and its runtime handlers on Talos and on Debian 13 with kubeadm or k3s, how the node agent reports the node on its Node, and where the node agent, the shim and `mica-controller` serve their metrics and send their spans ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 4 and 5). The cluster is the operator's; this document says what MICA needs of it.

Checked against the files this document names in the repository, by reading them and running the tests of `host/internal/nodecheck/` and `tooling/packages/`; a step marked "read" rests on reading alone. `make test-kubernetes` runs the steps of §Debian 13 with k3s on a node of k3s v1.36.8 (`e2e/kubernetes/node.sh`), on Ubuntu 24.04, whose package manager is Debian's; no step was run on Debian 13, on Talos or with kubeadm.

## Contents
- The node's requirements
- Kernels whose CPU limits a page fault escapes
- Talos
- Debian 13 with kubeadm
- Debian 13 with k3s
- The NodeReady condition
- Metrics and traces
- Snapshot chart of dev

## The node's requirements

The node agent checks each of these and names on the Node the ones the node does not meet (The NodeReady condition below).

| Requirement | What meets it |
|---|---|
| x86_64 | the node's machine, `uname -m`; MICA's packages and VMMs are built for amd64 alone |
| `/dev/kvm` | a CPU with VT-x or AMD-V and kvm_intel or kvm_amd loaded; a virtual machine with nested virtualization meets it, and its VMs are slower |
| the kernel modules kvm, tun, vhost_vsock and nf_tables | each loaded, built in, or installed under `/lib/modules/<release>/` for the running kernel |
| cgroup v2 | `/sys/fs/cgroup` is the unified hierarchy; boot with `systemd.unified_cgroup_hierarchy=1` where it is not |
| containerd 2 | the kubelet's container runtime, as the Node's `status.nodeInfo.containerRuntimeVersion` reports it, is containerd of major version 2 or later; check the version of a distribution's `containerd` package before relying on it, or run containerd from its upstream release or from k3s |
| the runtime handlers `mica-light` and `mica-computer` | checked only where the kubelet reports runtime handlers in the Node's `status.runtimeHandlers`; the Talos extension or the `mica-node` package below adds them |

Label each node that meets them `mica.garam.sh/node=true`: the RuntimeClasses' node selector keeps MICA's Pods on such nodes (`packaging/kubernetes/runtimeclasses.yaml`).

## Kernels whose CPU limits a page fault escapes

On Linux 6.18 and later, a thread in which the kernel itself waits for a userfaultfd page with a signal pending is not held by its cgroup's `cpu.max`, and uses it up. MICA v0.3.3 and earlier kept a restored VM's page server under the same limit, so a Pod with a CPU limit could stop for ever in a restore ("the Guest Agent is not reachable", "still running after 10s"). A later MICA keeps the page server outside the Pod's cgroup ([ADR 0226](../architecture/adr/0226-a-restores-page-server-runs-in-a-cgroup-of-its-own-outside-the-pods-and-a-machine-that-is-ended-leaves-its-cpu-limits-first-amending-adr-0015-and-adr-0177-item-3.md)). A VM restored before the upgrade to it keeps its page server under the Pod's limit, and can still hang, until it is restored again, as by a suspend and a resume of its Sandbox, or its Pod is replaced.

The page servers run in `/sys/fs/cgroup/mica-vmm-pages`, outside the kubelet's cgroup, so no Pod's limit and no limit of `kubepods` holds them. Each uses at most one CPU, and 64 MiB and 1/512 of its guest's memory; all of them together have the CPU weight 10, a tenth of a system service's, so they yield where the node's CPU is all in use. The overhead of `mica-light` has the scheduler count the 64 MiB. Count the 1/512 of the guests' memory, 2 MiB for each GiB, and some CPU for restores to what the kubelet reserves for the system (`systemReserved`).

What each kernel did with a program that takes such faults beside a program that answers them, under one `cpu.max` of half a CPU, on 2026-12-24:

| Kernel | Result |
|---|---|
| 6.12.117 (Debian 13) | no hang |
| 6.18.42 | hangs |
| 7.0.0-1020-azure (Ubuntu 24.04) | hangs |
| 7.3.9 (Arch) | hangs |
| 7.4 | hangs |

No release has a fix: 7.4 was the newest. The fix of CVE-2026-143491, in 6.18.67 and 7.4, is for another fault of the same limits and does not change this one.

On a node that must stay on v0.3.3 or earlier, either run a kernel before 6.18, or give the Pods of `mica-light` no CPU limit. A Pod that hangs already goes on when the limit of its cgroup is lifted on the node, `echo max > cpu.max` in the Pod's directory under `/sys/fs/cgroup/kubepods` (`kubepods.slice` with the systemd driver), or ends when it is deleted after that.

## Talos

The extension `mica-shim` carries the shim and adds both handlers to containerd ([ADR 0154](../architecture/adr/0154-the-shim-is-built-on-containerds-shim-library-of-the-2-2-line-so-it-starts-under-every-containerd-2-raises-the-task-events-itself-and-ships-to-talos-as-a-system-extension-image-make-packages-builds.md) item 5). It needs Talos v1.9.0 or later (`compatibility.talos.version` of `packaging/talos/manifest.yaml.tmpl`). Each release pushes it to the registry as `registry.garam.sh/mica/talos/mica-shim:<tag>` ([ADR 0190](../architecture/adr/0190-the-release-pushes-the-talos-extension-to-prefix-slash-talos-slash-mica-shim-signs-it-by-digest-and-lists-it-in-the-index-amending-adr-0178.md)), signed by digest as the other images are ([cluster-install.md](./cluster-install.md) §The release's bundle); the index entry names it `mica-shim-talos-extension`, with its digest.

Sidero's Image Factory accepts only official extensions, so a schematic of the public factory cannot name `mica-shim`. Put it on a node with a custom installer:

1. Build an installer with Talos's `imager` of the node's Talos version, holding the extensions the node has already, which you list again, and `mica-shim`: `imager installer --system-extension-image <image>` once for each, with the other arguments the Talos documentation gives for that version. `<image>` is `registry.garam.sh/mica/talos/mica-shim:<tag>@<digest>` for the extension. The flag is `--system-extension-image` of `cmd/installer/cmd/imager/root.go` in siderolabs/talos at release-1.9, read. The garam-dev bot nodes (Talos v1.13.8) were done this way with imager v1.13.8.
2. Push the installer image to a registry the nodes pull from.
3. Upgrade one node at a time, waiting for it to be ready before the next: `talosctl upgrade --nodes <node> --image <installer>`.

An operator who runs their own image factory can serve the extension there instead: a schematic lists extensions under `customization.systemExtensions.officialExtensions`, names the factory resolves from its own list of extensions (`pkg/schematic/schematic.go` in siderolabs/image-factory, read). Whether such a factory serves this image under a name is its configuration, not checked here.

The Talos kernel that siderolabs/pkgs builds has kvm, kvm_intel, kvm_amd, tun, vhost_vsock and nf_tables built in (`kernel/build/config-amd64` of release-1.9, release-1.10, release-1.11, release-1.12 and main: each `=y`, read), so the requirement table's modules need no `machine.kernel.modules` there. On a kernel where one is a module, such as a custom Talos kernel, add it to the machine configuration, as in this example for the Intel and vsock modules, and apply it:

```yaml
machine:
  kernel:
    modules:
      - name: kvm_intel
      - name: tun
      - name: vhost_vsock
      - name: nf_tables
```

## Debian 13 with kubeadm

1. Add the release's apt repository and its key as [install.md](./install.md) §Install the packages says, then install the package: `sudo apt install mica-node`. A dnf node installs it the same way from the dnf repository.
2. The package installs:

   | Path | What it is |
   |---|---|
   | `/usr/bin/containerd-shim-mica-v2` | the shim containerd runs for both handlers |
   | `/usr/share/mica-node/shim/mica-light.json`, `mica-computer.json` | each handler's shim configuration, which names the handler the shim passes to the node agent |
   | `/etc/containerd/conf.d/20-mica.toml` | the containerd 2 drop-in that adds both handlers, each passing a Pod's annotation `sandbox.garam.sh/probes` into its container's spec, where the node agent reads the VM's probes ([ADR 0170](../architecture/adr/0170-a-workspaces-probes-are-the-pod-annotation-mica-garam-sh-probes-which-containerd-passes-into-the-containers-spec-and-the-node-agent-gives-the-pods-machine-amending-adr-0155-item-3.md)); an upgrade keeps a change made to it |
   | `/usr/share/mica-node/k3s/config-v3.toml.tmpl` | the k3s template of the next section |

3. containerd reads `/etc/containerd/conf.d/*.toml` only where the `imports` of its configuration file `/etc/containerd/config.toml` names that pattern, and a containerd started without that file reads no drop-in (`cmd/containerd/command/main.go` and `cmd/containerd/server/config/config.go` `LoadConfig` of containerd v2.2.10, read). `containerd config default` of containerd v2.2.10 writes the pattern in `imports` (`cmd/containerd/command/config.go` there, read). So where the node has no such file, write one with `containerd config default | sudo tee /etc/containerd/config.toml`, and where its `imports` line lacks the pattern, add `"/etc/containerd/conf.d/*.toml"` to it.
4. Restart containerd, which reads the handlers at start: `sudo systemctl restart containerd`. The package runs no script and restarts nothing.
5. Check that containerd serves both handlers: `sudo crictl info | grep -A3 mica-light`.

## Debian 13 with k3s

k3s renders its containerd's configuration from a template of its own under `/var/lib/rancher/k3s/agent/etc/containerd/` (k3s's documentation, "Configuring containerd"), so the handlers go in that template, not in `/etc/containerd/conf.d`. Install the package as for kubeadm, then:

1. Copy the template into k3s's containerd directory: `sudo cp /usr/share/mica-node/k3s/config-v3.toml.tmpl /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl`. It is k3s's own configuration, `{{ template "base" . }}`, followed by both handlers. Where the node already has a template of its own, add the two `runtimes` tables of the package's template to it instead, their `pod_annotations` lines included: without them the VMs get no probes.
2. Restart k3s (`k3s` on a server, `k3s-agent` on an agent), which renders the template into its containerd's configuration and restarts its containerd.

The template is for a k3s release whose containerd is 2, which reads `config-v3.toml.tmpl`; a k3s whose containerd is 1.7 does not meet the containerd 2 requirement.

On a cloud kernel, such as Debian 13 genericcloud's, tun, vhost_vsock and nf_tables are modules that had to be loaded (garamsh/mica#1119). Load them now and at each boot:

```
printf 'tun\nvhost_vsock\nnf_tables\n' | sudo tee /etc/modules-load.d/mica.conf
sudo modprobe -a tun vhost_vsock nf_tables
```

k3s keeps the kubelet's credentials and containerd's run directory elsewhere than the chart's defaults, so set these values at the install ([cluster-install.md](./cluster-install.md) §Values):

```yaml
node:
  kubelet:
    kubeconfig: /var/lib/rancher/k3s/agent/kubelet.kubeconfig
    pkiDir: /var/lib/rancher/k3s/agent
  containerdRunDir: /run/k3s/containerd
```

## The NodeReady condition

The node agent `mica-node`, which the install bundle runs on each labelled node, checks the requirements at start and every 5 minutes after, and writes the Node condition `mica.garam.sh/NodeReady`:

| Status | Reason | Message |
|---|---|---|
| `True` | `RequirementsMet` | whether the node runs its VMs on bare metal or on nested virtualization |
| `False` | `RequirementsNotMet` | each requirement not met, with what is missing and what meets it, separated by `; ` |

`kubectl get node <name> -o jsonpath='{.status.conditions[?(@.type=="mica.garam.sh/NodeReady")]}'` reads it. A change made on the node, such as containerd restarted with the handlers, shows within 5 minutes without restarting the node agent. The node agent reads the host's `/dev`, `/proc`, `/sys` and `/lib/modules` under its `--host-root` flag, so a Pod that runs it mounts the host's `/` there and passes that path, and its ServiceAccount needs `get` on `nodes` and `patch` on `nodes/status`. Where it cannot read or write the Node, its log says why and names each requirement not met. ([workspace.md](../architecture/workspace.md) §Who runs where, `host/internal/nodecheck/`)

## Metrics and traces

Each program serves its metrics to Prometheus and sends metrics and spans over OTLP only when its `OTEL_` environment names an exporter ([ADR 0161](../architecture/adr/0161-every-program-of-mica-makes-its-metrics-and-spans-through-the-opentelemetry-sdk-of-lib-telemetry-serves-them-to-prometheus-and-pushes-them-over-otlp-only-when-the-otel-environment-names-an-exporter.md)). None of the addresses below carries authentication, so bind each where only the scraper reaches. (read)

| Program | Prometheus | OTLP | What it serves |
|---|---|---|---|
| `mica-node` | `metricsAddress: <host>:<port>` in the file `--node-api-config` names, beside its `nodeAPI` section; read at start, empty or no file serves none | the node agent Pod's `OTEL_METRICS_EXPORTER`, `OTEL_TRACES_EXPORTER` and `OTEL_EXPORTER_OTLP_*` | [workspace.md](../architecture/workspace.md) §The node agent's telemetry |
| `containerd-shim-mica-v2` | none: the shim serves no metrics | spans only, by `OTEL_TRACES_EXPORTER` and `OTEL_EXPORTER_OTLP_*` in containerd's environment, which the shim inherits: a systemd drop-in's `Environment=` for `containerd.service`, or for `k3s.service` and `k3s-agent.service` on k3s | [shim-api.md](../architecture/shim-api.md) §Telemetry |
| `mica-controller` | `--metrics-bind-address`, `:8080` by default, `0` for none, beside controller-runtime's own families | its Pod's `OTEL_METRICS_EXPORTER`, `OTEL_TRACES_EXPORTER` and `OTEL_EXPORTER_OTLP_*` | [workspace.md](../architecture/workspace.md) §mica-controller's telemetry |

A Pod's trace runs from containerd through the shim and the node agent to micad when each of them exports spans: containerd's own tracing (its plugin `otlp` of type `io.containerd.tracing.processor.v1`, which reads the same `OTEL_` environment, `pkg/tracing/plugin/otlp.go` of containerd v2.2.10, read) starts it, and each program continues the W3C `traceparent` it is sent. On Talos the shim inherits the environment Talos gives containerd; that is not checked.

## Snapshot chart of dev

Once a day, and on a dispatch of `.github/workflows/snapshot.yml` on `dev`, the head of `dev` is published, with no release tag, as the chart `oci://registry.garam.sh/mica/dev/charts/mica` at version `0.1.0-snapshot.<run number>.sha-<12 characters of the commit>`, and the images `registry.garam.sh/mica/dev/mica-node` and `registry.garam.sh/mica/dev/mica-controller` tagged `sha-<12 characters of the commit>`. The chart's `node.image` and `controller.image` name those two images by repository and by digest, so `helm install mica oci://registry.garam.sh/mica/dev/charts/mica --version <version>` runs the commit's own images; the registry's pull credentials go in `imagePullSecrets`. The run's job summary (`.github/workflows/snapshot.yml`) lists the versions and digests. `.github/workflows/daily.yml` makes the daily dispatch. A snapshot is neither signed nor supported, and a commit that is not the head of `dev` at a dispatch gets none; use a release for anything that outlives a test. This was not run: it rests on reading the workflow and the chart.
