# ADR 0244: A command may run in a process group of its own, which signals reach, and such commands are counted apart, amending ADR 0109

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A process of a computer's session is ended as a group: a halt and a signal reach everything it started ([computer.md](../computer.md), CC-26, CC-27, CC-39). The Guest Agent signals the first process of a command alone.
- The agent runs at most 16 commands at once ([ADR 0109](./0109-an-exec-may-take-input-and-a-time-limit-input-is-written-by-offset-and-a-seventeenth-command-is-refused-as-exhausted.md)), and the kubelet's exec probes are among them. Each caller of a session is promised 64 processes ([computer.md](../computer.md), CC-42), and a person needs their 64 while agents hold 128.
- The agent keeps up to 16 MiB of each command's output, which that many commands cannot have in a small guest.
- Callers of `exec` and `terminal` rely on what a signal and the bound do today.

## Decision

The rules are in [guest.md](../guest.md) and [runtime-api.md](../runtime-api.md), RA-204; this records what was chosen.

1. **A caller asks for the group** with `process_group`, release 20 of the runtime API and the Guest Agent's feature `process-group/v1`. A command without it behaves as before.
2. **The runtime refuses the field where the agent does not serve it**, rather than run the command without a group.
3. **A signal to such a command goes to its group**, also after the command ended while a process of the group lives. Its time limit ends the group too, also after the command ended.
4. **Such commands are counted apart**: at most 192 at once, and none of them takes one of the 16 places.
5. **They keep less output**: 256 KiB each, and the output of the oldest ended beyond 128 is dropped.

## Consequences

- Sessions that fill their places leave a probe its own.
- Each root of a guest, the guest's own or a container's, may run 208 commands at once in place of 16. It keeps up to 80 MiB of output for those with a group, and read buffers of up to 128 KiB for each that runs.
- The agent raises its limit of descriptors, and gives the commands it starts the one it had.
- The agent signals a group through a pidfd of its leader, which needs Linux 6.9; on an older kernel it does not serve the feature.
- The places are one pool: a caller that owes a person places counts them.
- A guest booted by an older release runs no session process until it is stopped and started.
- A program that left the group is not reached.

## Alternatives rejected

- **Make every command lead a group.** A signal to an `exec` would reach programs it reaches nowhere today.
- **Ignore the field on an older agent.** A halt would report a process ended while what it started runs on.
- **One bound for all, raised.** Sessions could still take the places a probe needs.
- **A cgroup for each command.** It also reaches a program that left its group, which the contract does not ask, and needs the agent to manage a cgroup tree in every guest.

## Signs the decision was wrong

- A command's output is dropped before its reader takes it, where 256 KiB was not enough.
- A small guest is out of memory with many commands.
