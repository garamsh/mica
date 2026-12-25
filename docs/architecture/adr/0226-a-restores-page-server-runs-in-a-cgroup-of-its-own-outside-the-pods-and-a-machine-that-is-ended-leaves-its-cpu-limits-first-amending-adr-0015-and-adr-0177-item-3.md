# ADR 0226: A restore's page server runs in a cgroup of its own outside the Pod's, and a Machine that is ended leaves its CPU limits first, amending ADR 0015 and ADR 0177 item 3

> Status: accepted
> Date: 2026-12-24

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Restores of Pods with a CPU limit stopped for ever, and their VMMs could not be ended within 10 s (issue #1419). Read on a node of Linux 6.18.42 and reproduced on it without a VMM:

- The guest's memory is served through userfaultfd ([ADR 0177](0177-a-firecracker-restore-maps-guest-memory-through-userfaultfd-served-from-the-snapshots-chunk-blobs-by-a-page-server-the-supervisor-starts-confined-as-the-vmm.md)). `handle_userfault` waits for a page in an interruptible sleep, which a pending signal ends at once. A fault of the guest's own access then returns to the VMM. KVM's own accesses to guest memory (`__copy_from_user` and `__copy_to_user` in `virt/kvm/kvm_main.c`) fault as the kernel's: such a fault is retried rather than given up unless the signal is fatal, so the vCPU's thread spins. Firecracker kicks its vCPU threads with signals.
- Since commit e1fad12dcb66b7f35573c52b665830a1538f9886 ("sched/fair: Switch to task based throttle model"), first released in Linux 6.18, a task over its `cpu.max` is stopped only on its return to user space. The spinning thread never returns, so nothing stops it.
- It uses up the `cpu.max` it shares with the page server. The page server is stopped as it should be, does not answer the fault, and the thread spins on.
- The overrun is a debt that the cgroup pays back by its quota, period by period. A throttled process that was killed gets to its exit only once that is paid: 7 s after a hang of 5 s, longer after a longer one.

One level of `cpu.max` above both is enough, the kubelet's on the Pod's cgroup. No version up to 7.4, the newest on this date, has a fix.

## Decision

1. **The page server runs in a cgroup of its own that is below no Pod's**: `<vmm_cgroup>-pages/<Machine>`, made by micad before the start and entered at creation. This replaces "the VMM's cgroup, whose limits the Driver raises by 16 tasks and 64 MiB" of ADR 0177 item 3. The rest of its confinement is as it was.
2. **It has limits of its own, which the Driver states**: `cpu.max` of one CPU, `pids.max` 16, and `memory.max` of 64 MiB and 1/512 of the guest's memory. The second part is for the guest's page tables, which the kernel charges to whoever resolves a page ahead of its fault. All page servers together have `cpu.weight` 10 on `<vmm_cgroup>-pages`, where a cgroup has 100 unless it is given another: on a node whose CPU is all in use they yield to its Pods, and since a weight is a share and no ceiling, none is stopped.
3. **A Machine that is being ended is moved to a cgroup without limits**, `<vmm_cgroup>-ending/<Machine>`, right after its supervisor is killed, or as soon as micad is asked to end one whose supervisor is gone. Each cgroup is killed (`cgroup.kill`) before its processes are moved, so no guest code runs without the limits: a vCPU with a kill pending does not enter the guest. The supervisor's own end cannot be waited for first, since it is the init of the VMM's PID namespace and ends after the VMM. The Pod's `cpu.max` is the kubelet's file, and micad does not write it.
4. **A supervisor that is gone does not mean that its VMM is.** Terminate waits for the Machine's cgroups to be empty before it reports success.
5. **micad ends later what it could not end in time.** A Machine is recorded as waiting for its end when a call told its VMM to end and it did not. micad tries again as it looks for ended VMMs, over its own restarts too, and then releases what the Machine held: the Machine of a failed restore ceases to exist, with its failure still answered to a repeat, and any other is Stopped. That is so of one whose Delete ran out of time too: it is not deleted, and the client deletes it again. The log names a VMM that still does not end once per 10 minutes. A Machine Faulted for another reason is left as it is, since its VMM may be running on purpose.

## Consequences

- The Pod's CPU limit stays and holds the VMM. The page server's CPU is outside it: at most one CPU for each VM, and for what a guest can cause by itself, one answer for each page of its memory. A guest that has taken over its VMM can drop pages and fault again without end, and keeps at most that one CPU busy.
- The kubelet counts neither the page server's CPU nor its memory as the Pod's. The overhead of the RuntimeClass `mica-light` still has the 64 MiB in it, so the scheduler does.
- A vCPU can still overrun the Pod's limit while a page is on its way. The time is the page server's to answer.
- A supervisor whose expiry passes ends its namespace without micad and so without item 3. Its VMM's threads may then wait for the quota before they are gone, until micad is asked to end the Machine; none of them runs guest code meanwhile.
- A supervisor of an earlier micad keeps its page server in the VMM's cgroup until its Machine is next started or restored, so a VM restored before the upgrade can still hang.
- An earlier micad does not know the mark of item 5 and drops it, and leaves the empty cgroups of items 1 and 3 where they are until the node reboots.

## Signs the decision was wrong

- A restore that stops for ever with the page server in its own cgroup.
- A node whose page servers together use CPU that its Pods were promised.
- Page servers ended by the kernel for their memory (`page_server_memory_events` in micad's log).

## Options considered

- **No `cpu.max` of our own where the Pod has one.** Rejected: the Pod's alone hangs.
- **`cpu.max.burst`.** Rejected: it hangs, since a spinning thread uses up any burst.
- **The VMM's `kvm-nx-lpage-recovery` thread in another cgroup.** Rejected: it slept in every sample, and the reproduction has none. CVE-2026-143491 is about such threads and is another fault: its fix, in Linux 6.18.67 and 7.4, is in the thread's own loop.
- **The page server under a real-time policy.** Rejected: it is then under no `cpu.max` at all and runs before everything else on the node.
- **The page server beside the VMM with a larger share.** Rejected: whatever is below the Pod's cgroup is stopped with it.
- **Raise the Pod's `cpu.max` for the time of a restore or an end.** Rejected: the kubelet owns the file and may write it at any time.
- **Restore from the whole memory file on affected kernels.** Rejected: it gives up what ADR 0177 is for on every current kernel.
