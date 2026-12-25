# ADR 0228: A Machine whose VMM is not gone is Faulted until it is, and an end that is pending stops neither micad nor another Machine (amends ADR 0033, ADR 0024 and ADR 0226 item 5)

> Status: accepted
> Date: 2026-12-25

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1425. [ADR 0226](./0226-a-restores-page-server-runs-in-a-cgroup-of-its-own-outside-the-pods-and-a-machine-that-is-ended-leaves-its-cpu-limits-first-amending-adr-0015-and-adr-0177-item-3.md) item 4 says that a supervisor that is gone does not mean that its VMM is: a killed VMM can be held in the kernel. Several places still took the one for the other and released a tap, a disk or a user that a VMM could still use:

- [ADR 0033](./0033-a-vmm-that-ends-on-its-own-moves-its-machine-to-stopped-with-the-reason.md) moves a Machine whose supervisor is gone to Stopped, at a look and at a start.
- A start, a restore or a conversion that failed, or that micad's own end cut short, and a Delete of a Machine that is not Faulted, did not look at the VMM.
- ADR 0226 item 5 marks a Machine for a later end only where a call told its VMM to end.

A Machine that is Faulted for this reason was in turn an error of the fencing expiry, which ended micad or kept it from starting, for every Machine of the node.

## Decision

1. **A Machine whose VMM is not gone is Faulted and marked as waiting for its end**, and keeps its network, its user and its disks. The mark of ADR 0226 item 5 is set by whatever finds the VMM: a call, the look for ended VMMs, a start of micad, or the fencing expiry. What item 5 does with a marked Machine stays. This amends ADR 0033: such a Machine is Stopped, with the reason ADR 0033 gives, once its VMM is gone and not when its supervisor is.
2. **Delete ends the VMM first in every state it applies to**, and one that cannot leaves the Machine Faulted, also where it was Created or Stopped. A Delete that fails also takes back a restart that was pending ([ADR 0062](./0062-a-machine-created-with-restart-on-boot-that-was-running-when-its-host-went-down-is-started-again-at-the-first-arming-in-the-new-boot.md)).
3. **A restore records the Machine it makes before it makes it.** Where micad ends during the restore and the VMM is not gone at the next start, that Machine exists, Faulted, as that of a failed restore does, and ceases to exist once the VMM is gone.
4. **An end that is pending is never an error of the daemon.** A start of micad waits for all the VMMs that are to end once, at most 5 s together, and then serves. They are ended side by side, and each step of the start has a part of the 5 s, so that one VMM that is stuck leaves the others the time to end. The fencing expiry ends all VMMs side by side and waits for their ends at most 10 s, or its part of the 5 s at a start; micad then goes on, and looks again every second at those it did not see end. The expiry does not wait for a Machine that a call holds: its VMM is ended all the same, and the Machine is settled once the call lets it go, by the expiry or, where a renewal came meanwhile, by the look for ended VMMs. The reason is then that the fencing expiry passed, and not that the VMM ended on its own (ADR 0033). The bound is on the ends, and the expiry still takes its turn after a start or a renewal under way.
   Inspect deadline takes its answer from the ends and not from the marks: the deadline has expired until the end of every VMM is confirmed, and everything has stopped only then. That covers a VMM whose Machine cannot be marked, because a call holds it, its record cannot be read or it is still being restored, and a micad that starts again asks for every end anew.
5. **The fence holds without that end**, for two reasons:
   - No guest code runs past the expiry. The supervisor counts the expiry itself ([ADR 0003](./0003-a-per-machine-supervisor-enforces-the-fencing-expiry.md)). It is the init of the VMM's PID namespace, so its end, by its own count or by micad's kill, kills every process there, and a vCPU with a kill pending does not enter the guest. Where a supervisor cannot be killed by micad, its own count still ends it.
   - The Machine is not started again beside its old VMM. It is Faulted, a state in which no start is accepted, whatever renewal arms the deadline, and it leaves that state only once the VMM's cgroups are empty.
6. **A converter whose VMM is not gone keeps its staging area and its user**, across a restart of micad too, and micad tries every 10 s to end it. This amends [ADR 0024](./0024-the-converters-user-holds-the-output-file-only-while-its-vmm-runs.md), by which the user stayed held until micad restarted. The user is read from the owner of the lent output. Which area belongs to which of several converters an earlier micad left is not known, so all lent areas are kept until all those converters are gone.

## Consequences

- A tap, a disk or a user is never given to another while a VMM may still use it.
- A Machine that was reported Stopped a moment after its supervisor ended can now be Faulted for as long as its VMM takes. A client that treats Faulted as final gives up on a Machine that micad would have stopped by itself.
- After an expiry with a VMM that does not end, the node serves, and its other Machines start again once the deadline is renewed.
- A client that waits for "everything stopped" after an expiry waits until the last VMM is gone.
- An earlier micad does not know the Machine in a restore's record and treats such a restore as it did.
- A restore that an earlier micad began has no such Machine in its record, so its tap is still not kept.

## Signs the decision was wrong

- Machines that stay Faulted for minutes with a VMM that is not gone, on a kernel where nothing holds it.
- Guest code, or a write to a disk, seen after the expiry from a Machine that is marked.
- Clients that delete Machines they would have kept, because they were Faulted for a moment.

## Options considered

- **A Stopped state that waits for the VMM's end.** Rejected: Stopped is what a client starts from and detaches disks in, and both would need a refusal of their own.
- **Keep the error of the expiry, and leave the restart to systemd.** Rejected: every start finds the same VMM, so no Machine of the node is served until it ends, and what ends it is micad.
- **Answer Inspect deadline from the marks of the Machines.** Rejected: a Machine that a call holds is marked late and one whose record cannot be read never, and meanwhile the answer would be that everything has stopped.
- **Wait at the start until every VMM is gone.** Rejected: the time is the kernel's and has no bound.
- **A name for each staging area that carries its image.** Rejected: it would free some areas sooner in a case with several stuck converters, which was never seen.
