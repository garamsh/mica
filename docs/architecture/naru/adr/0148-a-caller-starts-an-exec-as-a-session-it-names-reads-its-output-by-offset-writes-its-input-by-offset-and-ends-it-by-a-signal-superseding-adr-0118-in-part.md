# ADR 0148: A caller starts an exec as a session it names, reads its output by offset, writes its input by offset and ends it by a signal, superseding ADR 0118 in part

> Status: retired by PR #1250: the Machine API was removed with orch (garamsh/mica#1148); it was accepted
> Date: 2026-12-13

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for garamsh/mica#1032 part 1. It supersedes [ADR 0118](./0118-an-exec-takes-no-stdin-a-caller-writes-its-input-as-a-guest-file-first-and-a-timeout-or-a-signal-is-a-result-superseding-adr-0108-item-6s-stdin.md) in part: its rule that a Machine API exec takes no input applies to the one-shot `POST .../exec` only, which stands as it is, with its 600 seconds and its 16 MiB. The streaming exec that ADR and [machines.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/machines.md) §Open questions name is this one. micad's side is MICA ADR 0109.

## Context

- **What the caller needs.** garam runs `claude auth login` in a Machine: it starts the command, shows the URL the command prints while it runs, writes the code the user pastes to its stdin, and reads its exit status. A one-shot exec cannot: it answers once the command ended, and takes no input.
- **The transport's constraints.**
  - `lib/machineapi` is a module consumed outside this repository and takes no dependency beyond the standard library; it has HTTP/1.1 over mTLS and the Go client.
  - The request goes through orch, which keeps no record of a command and answers any caller's request on any member; and through hostd in single-host mode, which serves the same API itself.
  - A connection that carries a stream can be cut by any hop, and a caller must not lose a command with it.
- **What micad now offers.** MICA ADR 0109: an exec with an input, a write of input by offset, a time limit the guest holds, and the bound of 16 commands at once.

## Decision

1. **A session is a resource the caller names.** `PUT .../machines/{name}/execs/{id}` starts the command `id` of the Machine, with `command`, `timeoutSeconds` (at most 3600, 0 is 600; 422 above, naming the field) and `stdin`. `id` is a name in the form of a Machine's. The start is idempotent by `id`: the same body again answers the session as it stands, another body under the id is 409 `conflict`, and a command is never run twice. The answer is the session: `id` and `state`, `running` while it runs.
2. **The output is read by offset, as NDJSON over one GET.** `GET .../execs/{id}/output?after=N` answers 200 as long as the command runs. Each line is one JSON value:
   - a data line holds `offset`, `stream` (`stdout` or `stderr`) and `data` (base64): the output is one sequence of bytes, a chunk named by its offset in it;
   - the last line holds `status`: the session as it ended (`exited` with `exitCode`, `signal` and `timedOut` as the one-shot exec has them, or `notStarted` with `reason` and `exitCode` 127, or `cutShort` for a command the Machine's stop ended, which only a reader that is attached when the stop happens sees: once the Machine is stopped every session call is 409 `not-running`, so a reader that comes back reads that and not a status) and `endOffset`, the length of the output;
   - an empty line is a heartbeat, written at least every 15 seconds so that no hop takes the stream for idle.
   A stream that ends with no status line was cut, and the reader opens it again with `after` set to the end of the last data it had. A reader that has the status line has everything. `after` is any offset; the answer holds the chunks that end past it. Output is kept as the guest keeps it, the newest bytes up to its retention; an `after` below what is held is 410 `output-gone` with `earliest`, the offset it can read from.
3. **The input is written by offset.** `POST .../execs/{id}/input` takes `offset`, `data` (base64) and `close`, and answers `accepted`, the length the command has taken, and `closed`. A repeat takes nothing twice; an offset past what was taken is 422 `invalid`; a write above 256 KiB, or one that takes the session's input past 1 MiB, is 413 `invalid`; a session whose command ended, or that was started without `stdin`, is 409 `exec-ended`.
4. **A signal ends the command, and SIGKILL is the cancel.** `POST .../execs/{id}/signal` takes `signal`, 1 to 64 as on Linux, and answers 204. A signal to an ended command is 409 `exec-ended`. A caller that is gone leaves its command running until it ends or its time limit does: the session belongs to the Machine, so a caller that comes back reads it again.
5. **The time limit is the guest's** (MICA ADR 0109 item 3) and a session's output has no bound beyond the guest's retention, since the reader takes it while it runs. A session that reaches its limit ends `exited` with `signal` 9, `exitCode` 137 and `timedOut`.
6. **At most 16 sessions run in one Machine, with `stdin` or without.** A start past that is 429 `exec-limit`, a code of its own. The guest counts every command it runs, so a one-shot exec counts with the sessions, and the Machine's entrypoint does not.
7. **A session is the Machine's.** Its name is within the Machine and the caller's; another caller's request for it is 404 `not-found`, as for the Machine. A Machine that is not running answers 409 `not-running`. Sessions are not kept past the Machine's delete, and a stop ends its commands as it ends any.
8. **orch holds no state for a session.** It resolves the Machine to its host, sends the Machine's env, user and working directory with the start as it does with an exec, and passes the host's answers through; the output is relayed line by line with the connection's write deadline set for each write, since its listener's timeout is the one-shot exec's. A host's session is `session-<id>` at micad, and a host that does not answer is 503 `unavailable`.
9. **hostd in single-host mode serves the same calls** and passes them to its own host API.
10. **The one-shot exec is unchanged.** It keeps its body, its bounds and its answer.
11. **The spec release is 10.** `info` reports it, `openapi.yaml` states it, and the conformance scenarios `ExecSessionStream`, `ExecSessionEnd`, `ExecSessionLimit` and `ExecSessionGone` check MA-57 to MA-62, `ExecSessionStream` including another caller's 404 of item 7.

## Rationale

- **Why HTTP and not WebSocket or HTTP/2 streams.** A WebSocket needs a dependency `lib/machineapi` does not take and a second framing beside the API's JSON; HTTP/2 full duplex is not what a Go client reaches through a proxy, and a request body that streams does not survive a hop that buffers it. Reads and writes that each fit one HTTP request work through every hop, and the offsets make each of them safe to repeat.
- **Why the output is a GET the reader opens again.** A reader that is cut loses nothing: the offset is in the data. The same offset is what a caller that left comes back with.
- **Why the caller names the session.** orch keeps no state for it, a start that was lost is repeated with the same name, and the caller finds its command again by it.
- **Why a cancel is a signal.** A signal is the one operation a command has, and the Machine API already says what a signal's end is.
- **Why a caller's leaving does not end the command.** A caller that is cut by a hop must not lose a login in progress. Its time limit and the guest's bound are what end one that nobody reads.

## Consequences

- `lib/machineapi` gains the four calls, the types, `FollowExec`, which reads a session to its end and opens the stream again where it was cut, the codes `exec-limit`, `output-gone` and `exec-ended`, and `earliest` on an error body; its fake and conformance scenarios cover them.
- `lib/hostapi` has the same four operations at `/v1/microvms/{name}/execs/{id}`, the provisioner's alone, as the one-shot exec is.
- orch's Machine API handler writes a stream, which the 12-minute write timeout would cut: each write sets its own deadline.
- A caller reads a stream for as long as a command runs, up to the limit, so a deployment that puts a proxy with an idle timeout below 15 seconds in front of orch cuts it, and a reader opens it again.

## Signs the decision was wrong

- Readers of an output stream that are cut often, in a deployment that passes through a hop that buffers a response whole, which would show as a stream that delivers nothing until it ends.
- A caller that needs the command to end with the connection, which would show as sessions left running at their time limit.
- A caller that needs more than 16 sessions in one Machine.
