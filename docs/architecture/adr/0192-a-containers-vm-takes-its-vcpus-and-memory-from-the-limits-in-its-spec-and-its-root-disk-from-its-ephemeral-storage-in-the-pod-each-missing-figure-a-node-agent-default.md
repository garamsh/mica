# ADR 0192: A container's VM takes its vCPUs and memory from the limits in its spec and its root disk from its ephemeral storage in the Pod, each missing figure a node agent default

> Status: accepted
> Date: 2026-12-20

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Create Machine needs vCPUs, memory and, in the image form, a root disk size, and micad refuses zero for any of them (`runtime-api.md` §Machine lifecycle). [ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) item 3 has the node agent make a Pod's one container its VM, but no decision said where those figures come from, and `mica-node` sent none: the first Sandbox on a cluster was refused with "the Machine needs at least one vCPU and some memory" (garamsh/mica#1289).

containerd v2.2.6's CRI plugin writes a container's CPU quota and period and its memory limit into the spec's `linux.resources` (`internal/cri/opts` `WithResources`), from the kubelet's container limits; the `io.kubernetes.cri.sandbox-cpu-*` and `sandbox-memory` annotations are on the sandbox's spec only. Ephemeral storage is not in the spec; it is in the Pod the API server holds, which the node agent already reads. A Pod need not state any of them.

## Decision

1. **vCPUs and memory are the container's limits in its spec.** The vCPUs are the CPU quota over its period, rounded up; the memory is the memory limit, rounded down to a multiple of 2 MiB. A memory limit under 2 MiB refuses the create as invalid.
2. **The root disk is the container's ephemeral storage in its Pod.** The node agent reads the Pod by the spec's namespace, name and uid and takes the container named by `io.kubernetes.cri.container-name`: its `ephemeral-storage` limit, or its request without one, rounded down to 1 MiB. A Pod that cannot be read, or of another uid, refuses the create as unavailable, which the kubelet tries again.
3. **A figure the Pod does not state is a node agent default.** `--default-vcpus` (1), `--default-memory` (1Gi) and `--default-root-disk` (16Gi), set from the chart's `node.machineDefaults`. Without an API server every root disk is the default.
4. **A template snapshot is keyed by the figures too**, so a Sandbox restores only a template made at its own size.
5. **A RuntimeClass's `overhead.podFixed` is at least what its Driver adds to the VMM's cgroup beside the guest.** The VMM's cgroup is below the Pod's, which the kubelet caps at the container's limits plus this overhead, so a smaller overhead cuts the VMM short of what micad gave it. The figures are micad's: `mica-light` takes Firecracker's memory overhead with its page server's on a lazy restore (192Mi) and 250m of CPU, `mica-computer` Cloud Hypervisor's (128Mi) and 250m, and micad's CPU overhead for the VMM's cgroup (`cpu.max` beside the vCPUs) is 250m to match: a boot or a restore emulates its devices while the vCPUs are idle, so the VMM also uses the Pod's CPU limit. Each Driver's test fails when its overhead is above the RuntimeClass's in `packaging/kubernetes/runtimeclasses.yaml`, which the chart's test holds the chart equal to.

## What this amends

- [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) item 6's first values (`mica-light` 100m and 64Mi, `mica-computer` 250m and 128Mi) are replaced by item 5's, which follow MICA's overhead rather than a measurement.

## Consequences

- The RuntimeClass's `overhead` stays outside the guest: kubelet adds it to the Pod's cgroup, and the guest's memory is the container's limit alone.
- Every MICA Pod reserves 250m of CPU overhead on its node beside its own requests, which the scheduler counts, rather than a whole CPU that would halve a node's Pods; a change to MICA's overhead figures moves the RuntimeClasses with it.
- Whether 250m slows a boot or a restore is measured in garamsh/mica#1093 after v0.1.0-dev.10; if it does, the CPU overhead is raised again in both places.
- A container's CPU request without a limit gives the default vCPUs, not the request.
- A Pod without limits boots at the defaults, which its scheduling did not account for.

## Signs the decision was wrong

- Pods without limits are common enough that the defaults, not the Pod, size most VMs, and nodes are overcommitted by VMs the scheduler did not count.
- The API server read at a create delays or fails boots often enough that the root disk should come from the spec alone.
