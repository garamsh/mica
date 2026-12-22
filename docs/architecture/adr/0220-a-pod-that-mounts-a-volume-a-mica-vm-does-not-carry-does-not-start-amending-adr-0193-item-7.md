# ADR 0220: A Pod that mounts a volume a MICA VM does not carry does not start, amending ADR 0193 item 7

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0193](./0193-a-pod-is-one-vm-that-runs-its-containers-each-in-a-root-of-its-own-over-its-images-read-only-disk-and-the-runtime-api-holds-a-pod-form-machines-containers-superseding-adr-0155.md) item 7.2 ignores a PersistentVolumeClaim, a `configMap`, a projected, a CSI and every other volume but `emptyDir`. An image volume was carried after it (its erratum of 2026-12-20).
- An ignored volume leaves a directory of the container's root where the program expects the volume: what it writes to a claim is on the VM's root disk, the claim stays empty, and nothing reports it (garamsh/mica#833).
- Kubernetes' admission adds a projected volume holding the service account token, named `kube-api-access-*`, to a Pod that does not turn it off.

## Decision

1. **`mica-node` refuses, at the sandbox's create, a Pod whose container or init container mounts a volume that is neither an `emptyDir` nor an image volume**, naming the volume, its kind and what to do. The kubelet shows the refusal in the Pod's events.
2. **The service account token volume is the exception.** A projected volume named `kube-api-access-*` and mounted only at `/var/run/secrets/kubernetes.io/serviceaccount` is left out of the VM, as before.
3. **A volume no container mounts refuses nothing.**

## What this amends

- ADR 0193 item 7.2: the other volumes are no longer ignored. `hostPath` and secret volumes are still refused at admission.

## Consequences

- A Pod that started before and mounts such a volume does not start after the upgrade, a suspended Sandbox's next Pod included.
- A Pod that reads the Kubernetes API with its service account token still starts, and finds no token in the VM.
- A volume kind carried later is taken out of the refusal by the change that carries it.

## Signs the decision was wrong

- Operators remove mounts that did no harm, such as a `configMap` a program reads only when it is there, to get their Pods to start.
- A program fails late for the token the VM does not have, and refusing its Pod at start would have said why.

## Options considered

- **Refuse at admission too.** `mica-controller`'s webhook is another Go module, so sharing the rule means a new package under `lib/`; the node agent's refusal already reaches the Pod's events.
- **Refuse the token volume as any other.** Every Pod that does not set `automountServiceAccountToken: false` would be refused.
