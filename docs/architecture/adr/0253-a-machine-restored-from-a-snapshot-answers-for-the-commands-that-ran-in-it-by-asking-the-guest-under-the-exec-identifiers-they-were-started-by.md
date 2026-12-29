# ADR 0253: A Machine restored from a snapshot answers for the commands that ran in it, by asking the guest under the exec identifiers they were started by

> Status: accepted
> Date: 2026-12-30

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A snapshot holds the guest's memory, so the commands that ran when it was taken run on in each Machine restored from it, and the Guest Agent in it still holds their output, their input and their identifiers.
- micad keeps an exec record for each command with the Machine that started it. A restored Machine is another one, so every call on such a command answered not found, while the command ran.
- The node agent moves a sleeping workspace to the node's disk and restores it as another Machine ([ADR 0167](./0167-a-vm-asleep-on-the-nodes-disk-is-a-snapshot-whose-machine-is-ended-its-pod-memory-request-shrinks-in-place-and-a-wake-restores-at-once-on-the-nodes-wake-reserve-while-the-grow-is-asked.md)). The processes of the Computer contract ([computer.md](../computer.md)) are to go on over that, and a halt has to end them.

## Decision

1. **Read exec output, Write exec input, Resize terminal and Signal on a Machine that a Restore made ask the guest** when micad has no record of the exec on that Machine. A command the guest holds is answered as any other, and one it does not hold is not found.
2. **micad makes no record of such a command.** Its end is the guest's to answer, as a plugin's service is, and once the Machine has ended nothing is left of it.
3. **On a Machine that Create made nothing changes**: an exec micad has no record of is not found, and the guest is not asked.
4. This is release 26 of the runtime API (RA-212). The snapshot's format is as it was.

## Options considered

- **The exec records in the snapshot's config**, which the restored Machine takes up. micad would have an end to answer after the Machine ended too. It changes a stored format, and an exec identifier is unique on the node, so a record that is there twice, for the source and for each Machine restored, needs another key in the node's database.
- **The guest asked for every unknown exec, on any Machine.** One rule less, and an answer that needs no guest today would wait for one that is not reached.
- **The node agent ends the commands before it takes a snapshot.** A person's work would end because their computer slept.

## Consequences

- Two Machines restored from one snapshot each answer for their own copy of a command under the same exec identifier.
- An Exec on a restored Machine under an identifier its guest holds runs nothing and answers the guest's record of that command, as before.
- A client that kept a command's identifier reaches it after a restore, and one that did not cannot list it.

## Signs the decision was wrong

- A client needs the end of a command of a restored Machine after that Machine has ended.
