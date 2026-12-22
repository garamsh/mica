# ADR 0170: A workspace's probes are the Pod annotation mica.garam.sh/probes, which containerd passes into the container's spec and the node agent gives the Pod's Machine, amending ADR 0155 item 3

> Status: proposed
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

The node agent writes the Sandbox condition `mica.garam.sh/GuestReady` from the Machine's Guest Agent and its probes ([ADR 0057](./0057-a-machine-keeps-its-probes-and-the-daemon-follows-the-agents-results-in-memory-and-streams-each-change.md)), but it creates a Pod's Machine with no probes ([ADR 0155](./0155-the-node-agent-runs-a-pods-one-container-as-its-vm-on-the-runtime-api-of-the-handlers-micad-keeps-its-records-in-a-file-and-serves-wake-pause-and-exec-at-the-node-api.md) item 3), so the condition says only that the agent answered (garamsh/mica#1181). A Pod of a MICA RuntimeClass carries no liveness, readiness or startup probe, which admission refuses because the kubelet would run it against a paused VM ([ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 2), and a feature Kubernetes has no field for is an annotation (item 3).

Alternatives:

- **Take the container's Kubernetes probes and keep them from the kubelet** — rejected. A mutating webhook would have to move them out of the Pod spec, so the spec would say what nothing runs, and a liveness probe restarts and a readiness probe gates endpoints, neither of which micad does with a result (ADR 0057).
- **The Kubernetes probe shape in the annotation** — rejected. Its `grpc`, `host`, `httpHeaders` and `terminationGracePeriodSeconds` have no counterpart in the Guest Agent's probes ([ADR 0054](./0054-the-guest-agent-runs-the-workloads-probes-and-streams-their-results-and-acts-on-none.md)), so it needs a list of refusals and a translation, where the runtime API's `Probe` is what the Machine takes and has one parser.
- **Read the annotation from the API server at container create** — rejected. The create would wait on the API server and fail without it, and the Pod read can race the create; the spec is what containerd hands the shim, in the same call.

## Decision

1. **A workspace's probes are the Pod annotation `mica.garam.sh/probes`**, set in the `podTemplate` of its SandboxTemplate or Sandbox: a JSON array of the runtime API's `Probe` objects in their protobuf JSON form, such as `[{"name":"http","httpGet":{"port":8080,"path":"/healthz"},"period":"5s"}]`. A Pod without it gives its VM no probes.
2. **containerd passes it into the container's spec.** Each micad runtime handler names it in its `pod_annotations`: the `mica-node` package's drop-in and k3s template, and the Talos extension's part, carry `pod_annotations = ["mica.garam.sh/probes"]`, and the package check refuses a handler without it.
3. **The node agent gives it to the Machine** (amending ADR 0155 item 3): a container create reads the annotation from its spec and sends it as `CreateMachineRequest.probes`, in order. A value that is not a JSON array of probes, or holds a probe Create Machine refuses (RA-42), refuses the create as `INVALID_ARGUMENT`, naming the annotation and the probe, before the image is pulled and before anything is recorded. The Machine keeps its probes through a pause, a sleep on the node's disk and its restore (ADR 0057). A container whose VM is restored from a SandboxSnapshot ([ADR 0169](./0169-a-sandboxsnapshot-is-taken-and-deleted-by-the-node-agent-that-runs-its-sandbox-held-by-a-finalizer-and-a-sandbox-annotated-with-one-of-its-own-namespace-is-restored-on-that-node.md)) has its annotation checked the same way, before the restore, but `RestoreMachineRequest` takes no probes, so the restored Machine, like one restored from the node's disk, keeps the probes its snapshot recorded.
4. **GuestReady reads every probe alike.** It is `False` (`ProbeFailing`) while any probe fails, `Unknown` (`ProbePending`) while any has no result, and `True` only when the agent answered and all pass; there is no liveness, readiness or startup kind, and nothing acts on a result.

## Consequences

- A workspace's health in `mica.garam.sh/GuestReady` is its workload's, not only its agent's, and a client reads it with no call into the guest.
- The probes are fixed when the container is created: a change to the annotation reaches the VM with the next Pod.
- A node whose containerd configuration does not name the annotation gives every VM no probes, and nothing on the node can tell that from a Pod without probes; an operator who copies the handlers into a k3s template of their own copies the line too.
- A malformed annotation is seen at the container create, as the Pod's `CreateContainerError`, not at admission.

## Signs the decision was wrong

- Clients want micad to restart a workspace whose probe fails, or to keep a failing one out of a Service's endpoints.
- Workspaces on a node report `GuestReady` with no probes while their Pods carry the annotation, because the node's containerd configuration lost the line.
- Clients change a running workspace's probes often enough that a new Pod for each change costs too much.
