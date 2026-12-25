# ADR 0222: An exec whose output a client follows waits for it as on a pipe, and one that lost output ends as failed, amending ADR 0126 item 1

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The Guest Agent keeps the newest 16 MiB of a command's output by default and never makes the command wait. A command that wrote faster than `kubectl exec` read had its older output dropped, the node agent went on from the oldest byte held, and the exec ended with the command's own exit code (garamsh/mica#1386).
- The agent is PID 1 and must not hold more than its retention.
- An exec's reader may leave while the command writes, and that must leave nothing stuck (garamsh/mica#1380).
- containerd reads an exec's output from FIFOs whose only writer was the node agent, so the node agent's restart ended the reader's stream.

## Decision

1. **A client asks for the hold when it starts the command.** `hold_output` on Exec, release 17 of the runtime API and the Guest Agent's feature `hold-output/v1`. While the output the client has not taken fills the retention, the agent stops reading the command's output, and the command waits in its write.
2. **A read after an offset says that everything before it was taken.** There is no message of its own for it. The agent ends a held read's stream after half the retention, and micad ends one whose channel broke instead of resuming it, so the client reads again after the last byte it took.
3. **The node agent holds the execs of the shim, and the node API's execs and terminals.** Without the field a command keeps its newest output and never waits, and a container's own output stays so.
4. **Streams not kept whole are a failure.** Where output was dropped all the same, a line on the command's stderr says how many bytes are missing, and an exit code of 0 becomes 137. For a container's own output the node agent logs one warning with the number of bytes at each gap.
5. **A reader that left holds nothing.** The node agent goes on taking the output of a shim's exec and drops it; the node API kills an exec whose caller left and hangs a terminal up. The node agent does the same to a node API command its own stop or end leaves without its call: at a stop before it waits for the calls, and after a kill at its next start, from a record it keeps of each. A command nobody opened a read for in 4 hours, the time the kubelet keeps an idle exec stream, is held no longer.
6. **The shim holds an end of each of an exec's FIFOs** from the exec's start to its exit, a write end of the outputs and a read end of the input, and neither writes nor reads. A node agent started again continues after the offset it recorded: a stop loses and repeats nothing, the input it had read and the command not taken being kept in its records. The records say whether the node agent stopped; after one that did not, it may have written a chunk, at most 64 KiB, or read input that it did not record, so an exec it relayed goes on and item 4 applies, its line saying that output may be repeated and input missing. It applies as well where nobody held the input FIFO while the node agent was away, as with an older shim, and its writer is gone, and where no writer had opened it before the stop and none is there after: the command is given the end of its input and the line says that input may be missing.

## What this amends

- [ADR 0126](./0126-the-containerd-shim-forwards-each-task-api-call-to-the-node-agent-over-a-versioned-grpc-shim-api-on-a-unix-socket-and-one-runtimeclass-per-vmm-names-a-handler-of-its-own.md) item 1: the shim still copies no stream, and now holds the open files of item 6.

## Consequences

- An exec delivers every byte to a reader of any speed, and the guest holds no more for it than before.
- A command whose reader stops reading and stays connected waits as long as the reader does.
- On a VM restored with an older Guest Agent the command does not wait, and item 4 applies.
- A killed node agent fails each exec that runs then, one that wrote nothing at the time too, since the records cannot tell. So does the first start after an upgrade from a node agent that leaves no mark of its stop.
- An exec started by a shim older than item 6 ends as failed when the node agent restarts in the middle of its output, or after its input's writer left with input the node agent had not read, where it ended as a success before.

## Signs the decision was wrong

- Execs hang on readers that no longer read, and the 4 hours are what ends them.
- The reads opened again after each half of the retention show in an exec's throughput.

## Options considered

- **An acknowledgement message.** A call for every client and layer to carry, for what the offset of a read already says.
- **A larger retention.** It moves the length at which output is lost, and costs the guest memory for each command.
- **Every command held.** A detached command nobody reads would stop.
- **A record before each chunk is written.** It would tell which execs a kill left in doubt, for twice the writes of the state file on every exec's output.
- **gRPC's own flow control.** What it has let through is in buffers on the way, not taken, so a channel reset would lose it.

## Errata

- 2026-12-23. The decision stands. §Consequences says "An exec delivers every byte to a reader of any speed", and Decision item 4 that an exec that lost output ends with a line on stderr and 137. Both hold as far as containerd, and not as far as the client: `kubectl exec` can lose the end of its output, the line and the status after containerd has them, and then ends with success (garamsh/mica#1412; [kubernetes/kubernetes#142376](https://github.com/kubernetes/kubernetes/issues/142376), open on 2026-12-23). Reproduced without MICA's code over `k8s.io/cri-streaming` and `k8s.io/apiserver` v0.36.8: a server that writes the exec's status 137 and closes while the client has stalled for 11 seconds, behind the apiserver's translating handler, whose client pings the connection every 5 seconds. The client returned no error and part of the output. [shim-api.md](../shim-api.md) SA-9 says what a client can do.
