# ADR 0227: A snapshot is written within the memory limits over the VMM and refused where they leave no room, amending ADR 0015

> Status: accepted
> Date: 2026-12-24

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A VMM writes a snapshot through the page cache, which counts against the memory limit of its cgroup and of the Pod's. A node of v0.3.3 had Cloud Hypervisor OOM-killed while it wrote one, and the VM's memory with it (garamsh/mica#1420).
- A VMM restored lazily from a snapshot reads its guest memory as it is first touched, and the write of the next snapshot reads the rest.
- [ADR 0202](./0202-a-suspend-that-keeps-failing-ends-its-pod-without-its-memory-after-three-attempts-or-its-grace-period-a-suspends-take-runs-on-a-bound-of-its-own-and-a-pass-keeps-a-just-finished-suspends-snapshot-for-a-grace-amending-adr-0187-items-2-4-and-8.md) bounds how long a failing suspend holds a Pod.

## Decision

1. **The VMM cgroup's `memory.high` is 32 MiB below its `memory.max`**, where the kernel throttles the writer.
2. **A Driver refuses a snapshot as precondition failed where a limit over the VMM leaves less than the write takes** beside what the kernel cannot reclaim: 32 MiB, and for a lazily restored VMM what the write may still read, which is at most the guest memory not resident and at most the bytes of the chunks the snapshot it was restored from stores. A page with no stored chunk is mapped with the zero page, which charges nothing. The refusal names the cgroup, and the VM goes on running.
3. **ADR 0202's bound stays.** A refusal counts as any other failed suspend. The refusal leaves the VM running at the micad API; on Kubernetes the Pod then ends, after three failed attempts or the grace period of the Pod ([ADR 0202](./0202-a-suspend-that-keeps-failing-ends-its-pod-without-its-memory-after-three-attempts-or-its-grace-period-a-suspends-take-runs-on-a-bound-of-its-own-and-a-pass-keeps-a-just-finished-suspends-snapshot-for-a-grace-amending-adr-0187-items-2-4-and-8.md)), without its memory, with a `SuspendMemoryNotKept` event that carries the reason. A Pod that is being ended must end, or it blocks a node drain.

The 32 MiB are a chosen margin, not a measured minimum.

## What this amends

- [ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md): the VMM's cgroup has `memory.high` beside `memory.max`. A page server in a cgroup of its own ([ADR 0226](./0226-a-restores-page-server-runs-in-a-cgroup-of-its-own-outside-the-pods-and-a-machine-that-is-ended-leaves-its-cpu-limits-first-amending-adr-0015-and-adr-0177-item-3.md)) has none.

## Consequences

- A suspend that does not fit ends in an event that says why, not in a VMM killed in the middle of its write.
- A VM that does not fit is not kept on Kubernetes: its Pod ends and the next boots cold.
- A VMM started by an earlier release has no `memory.high` until it is started again.

## Signs the decision was wrong

- A VMM is OOM-killed while it writes a snapshot the check let through.
- Suspends are refused that would have fitted.

## Options considered

- **A larger RuntimeClass overhead alone.** It raises what every Pod reserves and leaves the kill possible at a smaller limit.
- **A refusal that holds the Pod past ADR 0202's bound.** The Pod would block a node drain.
- **No check.** The kernel kills the VMM, and nothing says why.
