# ADR 0109: An exec may take input and a time limit, input is written by offset, and a seventeenth command is refused as exhausted

> Status: accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mvmd#1032 part 1. It adds to Exec in [runtime-api.md](../runtime-api.md) and to the Guest Agent's exec table in [guest.md](../guest.md), and extends [ADR 0014](./0014-the-guest-agent-serves-a-grpc-contract-it-owns-over-vsock.md)'s contract and the outcome kinds of [ADR 0004](./0004-the-runtime-api-is-grpc-on-a-unix-socket-with-committed-generated-code.md). naru's side, the Machine API's exec session, is naru ADR 0148.

## Context

- **What an exec takes.** `ExecRequest` has the command, the environment, the working directory and the user. It has no input and no time limit: a caller that wants a command's input writes a file first, and a caller that wants a limit signals the command itself (garamsh/mvmd#837 asked for the input, #884 for the limit and the streaming; the limit's ask was answered in #969 by the host).
- **What a caller needs.** garam runs `claude auth login` in a Machine: the command prints a URL, waits for a code the user pastes, and then ends. The code exists only after the command started, so no file written first holds it.
- **What the guest holds already.** The exec table keeps each command's output by offset and answers a repeat of an exec with the same record. A command's stdin is today the null device.

## Decision

1. **An exec may ask for an input.** `ExecRequest.stdin` makes the command's stdin a pipe the guest holds open. Without it the stdin is the null device, as before.
2. **Input is written by offset.** A new call, `WriteExecInput`, takes the exec ID, an offset, bytes and `close`. The guest keeps how many bytes it has taken; a write whose offset is below that takes only the bytes past it, and one above it is invalid. So a repeat after a lost answer takes nothing twice. `close` ends the command's stdin, once; a repeat of it is the same answer. The answer is the length taken and whether the input is closed. A write to a command that has ended, one that was started without an input, or one whose input is closed and which has new bytes, is a precondition failure.
3. **An exec may ask for a time limit.** `ExecRequest.timeout_seconds` makes the guest end the command with SIGKILL at it, and the record says `timed_out`, true only for a command that ended by that signal. 0 is no limit, as before. The limit is the guest's, so it holds when the host or the channel is gone.
4. **The guest runs at most 16 commands at once.** A start past that, whose ID is new, is refused with the gRPC status `RESOURCE_EXHAUSTED`; a repeat of a start that was taken is not a new command. A command counts whether it has an input or not, since each holds a process and its retained output until it ends; the one-shot exec counts with them. The Machine's entrypoint is not counted: only the commands an exec started are. The count is of commands that run, so one that ended frees its place.
5. **A refusal for a bound the guest holds is a new outcome kind.** The runtime API's outcome kind `EXHAUSTED` (`OUTCOME_KIND_EXHAUSTED`, gRPC `RESOURCE_EXHAUSTED`) is the guest's refusal of a start past its bound. It is not precondition failed, which is a state the client can change by a call of its own on this Machine, and not failed, which says nothing a client may act on.
6. **The runtime API's `WriteExecInput` limits one call to 1 MiB.** The host's bound on a session's whole input is its own.
7. **`v1alpha2` stays.** Each addition is a field, a value or a call that a client of the version ignores or does not make.

## Consequences

- A client that sets none of the new fields sees no change. A Guest Agent and a daemon of one release speak it, since the daemon and the agent ship together.
- Every layer between the guest and a caller maps one more outcome, which the host API and the Machine API name as `exec-limit`.
- A command holds a process, a pipe and its retained output until it ends; the bound of 16 is the guest's protection, and the host's timeouts end what a caller leaves. A one-shot exec that starts while 16 commands run is refused with the same status, which it did not have before.

## Signs the decision was wrong

- A caller needs more than 16 commands in one Machine at once, which would show as `exec-limit` in a Machine's normal use.
- A caller needs a command's input to be a terminal (line editing, a password prompt that reads the tty), which a pipe cannot give; that is a console, and a new decision.
- The offset rule is found to hide a lost write: a caller whose repeat took bytes it did not mean to send, which would show as a command reading input its caller did not write.
