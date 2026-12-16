# Shim API Conformance

Which `shimapitest` scenario checks each requirement of `shim/v1alpha1`, `docs/architecture/shim-api.md`, whose `[SA-<n>]` tag is the ID here, and what no scenario checks. A scenario is the exported function of that name in `lib/shimapi/shimapitest`, which `Run` runs; an implementation answers for the "Not checked" column by its own tests.

| ID | Requirement | Scenario | Not checked |
| --- | --- | --- | --- |
| SA-1 | `Info` lists the versions served | `Info` | A previous minor's version |
| SA-2 | Create holds a created container; a container needs its sandbox | `Lifecycle`, `KillAll`, `Refusals` | The VMM chosen by the handler, the cgroup the VMM runs in, the mounts |
| SA-3 | Start runs a created process and answers its pid | `Lifecycle`, `Exec` | None found |
| SA-4 | Exec registers a process in a running container | `Exec`, `Refusals` | None found |
| SA-5 | Kill ends a process with 128 plus the signal; `all` reaches the exec processes | `Lifecycle`, `Exec`, `KillAll` | A signal other than SIGKILL, a signal a process survives |
| SA-6 | Wait answers the exit status and time | `Lifecycle`, `Exec`, `KillAll` | A wait the caller cancels |
| SA-7 | State answers status, pid, exit and bundle | `Lifecycle`, `Exec` | `PAUSED`, a sleeping VM answered `RUNNING`, the stdio paths |
| SA-8 | Delete removes a stopped process, a container with its execs, a sandbox once no container names it | `Lifecycle`, `Exec`, `KillAll` | Delete of a process that was never started |
| SA-9 | The node agent relays the streams at the stdio paths | none | All of it; the fake runs no process |
| SA-10 | A malformed request is `INVALID_ARGUMENT` and changes nothing | `Invalid` | Each rule but a malformed id, a sandbox naming another and signal 0 |
| SA-11 | Unknown ids and a kill of an exited process are `NOT_FOUND` | `Refusals`, `Lifecycle`, `Exec`, `KillAll` | None found |
| SA-12 | A held id is `ALREADY_EXISTS` | `Refusals`, `Exec` | None found |
| SA-13 | A call the state does not allow is `FAILED_PRECONDITION` | `Refusals`, `Exec`, `KillAll` | None found |
