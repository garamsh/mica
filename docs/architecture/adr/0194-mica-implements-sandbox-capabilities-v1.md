# ADR 0194: MICA implements sandbox-capabilities v1

> Status: accepted; items 1 and 6 and the erratum of 2026-12-21 on where the specification lives amended by [ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)
> Date: 2026-12-20

결정 (sauce, 2026-12-20, cupa 정리)

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

garam and the VM runner are to be separated. garam is to know only Kubernetes standards (agent-sandbox's `Sandbox`, `SandboxTemplate`, `SandboxWarmPool` and `SandboxClaim`, `RuntimeClass`, and CRI exec) and one public, versioned, runner-neutral specification of the extra abilities a runner may offer. Until now the caller-facing names were micad's own, under `mica.garam.sh`, and a caller learned what micad can do by knowing micad.

## Decision

1. **The specification is a repository of its own.** The capability specification lives in garamsh/sandbox-capabilities, with its own semantic versions and its own capability versions; this repository does not copy it. MICA implements v1 of it as tagged v1.0.0-rc.2, one implementation among any that follow. micad still knows no caller (ADR 0125 item 1).
2. **The first version changes only the public contract.** The names a caller sees move to the specification's, a RuntimeClass announces what it does, and nothing else about what micad does changes.
3. **The caller-facing names move from `mica.garam.sh` to `sandbox.garam.sh`**, as the specification's `annotations.md`, `capabilities.md` and `crds/` spell them, and the old names are not kept working, since nothing is released:
   - the API group of `SandboxSnapshot`, `TrustPolicy`, `EgressPolicy` and `EgressRoute`, `sandbox.garam.sh/v1alpha1`;
   - the annotations `probes`, `wake-ports`, `suspend-snapshot`, `from-snapshot`, `template-snapshot`, `prebake`, `plugins`, `plugins-status`, `restart-requested`, `restart-observed`, `egress-policy`, `principal`, `node-endpoint` and `exposed-ports`;
   - the conditions `GuestReady`, `Sleep` and `Plugins`;
   - the finalizer `snapshot` of a `SandboxSnapshot`;
   - the node API's problem type prefix, `tag:sandbox.garam.sh,2026:node-api/`.
4. **The names of MICA's own operation stay under `mica.garam.sh`**: the node label and taint `mica.garam.sh/node` and `mica.garam.sh/bot`, the Node conditions `NodeReady` and `ReleaseWindow`, the RuntimeClass annotation `controller-release`, the annotations `cordoned-for-reboot`, `suspended-for-node`, `sbom` and `sandbox-id`, the webhook configuration names, the token broker's file path, micad's node configuration `apiVersion`, and the RuntimeClasses `mica-light` and `mica-computer`.
5. **The node API follows the specification's `node-api.md`.** The default ServiceAccount token audience is `sandbox-node-api`, the chart's ClusterRole is `sandbox-node-api`, bound to nobody, and a file patch whose file is at neither digest is `file-conflict` (409) rather than `sandbox-not-running`.
6. **Each RuntimeClass announces its capabilities** in the annotation `sandbox.garam.sh/capabilities`, a list of `<name>/v<N>` that the chart renders and the operator can override. A capability is listed only for what the class does, and `grow-disk` is not listed, since a root disk never grows.
7. **The egress route placeholder is `{sandbox-route:<name>}`**, bound by `mica-node` in place of `{mica-route:<name>}`; the old form is not accepted.
8. **The root disk is sized from `ephemeral-storage`**, as the specification's basic functions say and [ADR 0192](./0192-a-containers-vm-takes-its-vcpus-and-memory-from-the-limits-in-its-spec-and-its-root-disk-from-its-ephemeral-storage-in-the-pod-each-missing-figure-a-node-agent-default.md) item 2 already does.
9. **A cluster limits its workspaces with a `ResourceQuota`.** `mica-controller` has no `--max-sandboxes`, no chart value for it and no 429 `machine-limit` refusal; it was the remnant of the earlier orchestrator's fleet limit. A cluster limits the workspaces of a namespace with the standard `ResourceQuota` on `count/sandboxes.agents.x-k8s.io`. The daemon's node-local `MachineLimit` (the VMM UID range and the addresses, in `runtime_info`) is the node's physical limit and stays.
10. **A class that does not announce multi-container refuses a second container at admission.** `/validate-pod` refuses a Pod of a MICA RuntimeClass with more than one regular container or with an init container, and says in the reason that the RuntimeClass does not announce multi-container. The MICA classes announce multi-container/v1 since ADR 0193, so they admit a second container, an init container and a sidecar, and this refusal holds for a class that does not announce it. The node API's container parameter is left to garamsh/mica#1293.

## What this amends

Each of these ADRs names something item 3, item 5 or item 7 renames; its body stays as written and reads with the new name:

- ADR 0118, 0122, 0166, 0167, 0169, 0170, 0172, 0173, 0174, 0176, 0184, 0187, 0188, 0189 and 0191: the annotation, condition, finalizer and API group names of item 3.
- [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md): the problem type prefix and the audience `mica-node-api`, and the ClusterRole of that name, by item 5.
- ADR 0118 Consequences: the cluster's Sandbox limit and its 429 `machine-limit` refusal, by item 9.
- ADR 0175 and 0183: the placeholder `{mica-route:<name>}`, by item 7, and the API group of item 3.

## Consequences

- A cluster installed from an earlier build has CRDs and annotations under the old names; none is released, so there is no migration.
- A caller reads a class's capabilities and uses the names a capability enables only when it is listed.
- A change to what micad serves that touches a capability's guarantee is a change to the specification first, in its own repository.

## Signs the decision was wrong

- A capability the specification names cannot be served the same way by a second implementation, so the specification has taken micad's shape rather than a neutral one.
- Operators override the announcement often enough that it is not read from what the class does.

## Errata

- 2026-12-21. The decision stands. Item 1 says the specification is "a repository of its own" and names garamsh/sandbox-capabilities; that repository is archived, and the specification lives in the garamsh/garam repository, in the folder `specs/sandbox-capabilities/`, as its own versioned module (tags `specs/sandbox-capabilities/v1.0.0-rc.1` to `rc.4`; module path `github.com/garamsh/garam/specs/sandbox-capabilities`, which has its `go.mod` since `v1.0.0-rc.4`). A specification that belongs to one system lives in that system's repository, and only a project that runs on its own (micad, sluice, codehub) has a repository of its own. micad imports the specification only as that module and still knows nothing of garam's code. Item 1's "this repository does not copy it" and the versioning stand; the pinned tag of item 1 is `specs/sandbox-capabilities/v1.0.0-rc.2`.
- 2026-12-21. The decision stands. The tag MICA pins is `specs/sandbox-capabilities/v1.0.0-rc.5`, in place of `v1.0.0-rc.2`: it states `context.actor` of the node API's AuthZEN request (garamsh/garam#3238), which [ADR 0204](./0204-the-node-api-passes-the-callers-actor-to-the-decision-server-in-context-actor-and-caches-a-decision-per-actor-amending-adr-0125-items-6-and-8.md) implements.
