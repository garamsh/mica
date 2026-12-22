# ADR 0198: A Pod's port-forward reaches its VM through the node agent, which serves each declared TCP port on localhost in the Pod's network namespace

> Status: accepted
> Date: 2026-12-21

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

The kubelet's Pod port-forward (`pods/portforward`, what `kubectl port-forward` and garam's workspace `Dial` use) is served by containerd's CRI plugin, not by the runtime: it enters the Pod's network namespace, the one it made and the CNI set up, and dials `localhost` at the port there. Under [ADR 0193](./0193-a-pod-is-one-vm-that-runs-its-containers-each-in-a-root-of-its-own-over-its-images-read-only-disk-and-the-runtime-api-holds-a-pod-form-machines-containers-superseding-adr-0155.md) a Pod's containers run in its VM, whose tap and address are micad's ([ADR 0011](./0011-each-machine-gets-a-routed-tap-and-addresses-micad-assigns.md)), so nothing listens in that namespace: the dial is refused, and the caller sees its stream end. garam's check DIAL-1 failed that way on garam-dev with MICA v0.1.0-dev.12: the connection was taken, and the read of the echo met EOF.

The shim cannot serve it: containerd's CRI plugin does the dial itself and asks the shim nothing. Redirecting every loopback port of the namespace to one listener would forward ports no container declares, and needs nftables in every Pod's namespace.

## Decision

1. **The node agent records a sandbox's network namespace.** At a sandbox's create it keeps the path the spec's `linux.namespaces` names for `network`, and finds it under `--host-root`, following each link in the host's root, such as `/var/run` to `/run`.
2. **It serves each declared TCP port there.** For each running VM it holds, it listens on `127.0.0.1` at each TCP `containerPort` the Pod's containers and init containers declare, inside the Pod's network namespace, and passes each connection as a wake port is passed ([ADR 0189](./0189-a-wake-port-is-a-node-port-a-pods-annotation-pairs-with-a-guest-port-served-by-the-node-agent-and-a-port-two-pods-name-stays-with-the-pod-it-serves-amending-adr-0118-item-2.md) item 2): it wakes the VM, dials the same port at the VM's address and copies both ways. A port whose VM stops or whose Pod leaves is closed.

## Consequences

- `kubectl port-forward` and every caller of `pods/portforward` reach a declared port of a Pod's VM, and wake it if it sleeps.
- Only declared TCP `containerPort`s are forwarded. A port-forward to a port no container declares, or to a UDP one, is refused, as a dial to a port nothing listens on is, where Kubernetes forwards any port; a caller that forwards a port must have the Pod declare it.
- A sandbox created by a node agent before this records no namespace, so its Pod's ports are forwarded only once the Pod is made again.
- The node agent reads the Pod from the API server to know its ports, as it reads the wake-port annotation, so a node agent without one forwards nothing.

## Signs the decision was wrong

- Callers forward ports their Pods do not declare, such as a debugger's, often enough that every port must be forwarded.
- The listen in a Pod's namespace fails on a distribution whose CRI plugin keeps the namespace where the node agent's `--host-root` does not reach it.
