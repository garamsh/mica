# ADR 0073: a Machine carries the annotations its client sets at create, and micad keeps them opaque and unchanged

> Status: accepted
> Date: 2026-11-29

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Recorded for garamsh/mica#851. A client that drives micad has facts about a Machine that micad has no use for and no field for: which of the client's objects the Machine belongs to, who asked for it, and the like. The client can keep them itself, but then a Machine micad reports and a record the client lost the connection before writing are two things to reconcile. [runtime-api.md](../runtime-api.md) §Calling rules has the client choose every identifier so that it can look up what a dropped call made; a client-held fact about the same Machine has the same need.

The runtime API names nothing of its client ([runtime-api.md](../runtime-api.md) §Scope and version), so micad cannot be given fields shaped like the client's facts. It can keep a client's text it does not read.

## Decision

`CreateMachineRequest` takes an optional `annotations`, a map of string to string, and `Machine` reports it. micad stores it with the Machine and never reads, orders, rewrites or acts on a key or a value.

- **Written at create, never changed.** There is no call that changes it. A Machine's annotations are what its Create Machine call set, in every state, through Stop, Start, Pause, Resume, a restart of the daemon, and a snapshot and its restore. Inspect and List answer them byte for byte. A Machine created without them reports none.
- **Both forms take it.** The image form and the OS form.
- **A restore keeps them.** A snapshot records the annotations of the Machine it was taken from, and a Machine restored from it carries those, as it takes its other run configuration from the snapshot. Restore Machine has no field of its own for them.
- **Bounds.** The keys and values together are at most 16 KiB, counted in bytes (`MaxAnnotationBytes`, `daemon/internal/machine/annotations.go`). A key is not empty. A key or a value holds no NUL and is valid UTF-8, since a protobuf `string` is; apart from that it may hold any text. A request outside these is rejected as invalid, naming the bound and, for a key or a value, the key and never the value, and creates nothing. Text that is not UTF-8 is refused by the Machine domain, as invalid, wherever a handler sees it, but over gRPC it does not get that far: the Go client fails at its own marshal and sends nothing, and bytes sent raw by another client are refused by gRPC's decoding before the handler, as `Internal` and not as invalid. The runtime API promises invalid only for what a handler sees. The bound is a requirement of the API, stated in runtime-api.md, and the check is the Machine domain's, where the other bounds on a create are.
- **Idempotency.** The annotations join the parameters a repeat of Create Machine is compared on. The same identifier and request ID with other annotations is a conflict and changes nothing. An absent map and an empty one are the same.
- **The version stays.** An optional field keeps `v1alpha2` by runtime-api.md's rule for changing the version.
- **Disks have none.** The same field on Disk is not added. A disk is made four ways (empty, from a disk snapshot, from contents, and as a Machine's own root disk), and a root disk is made by Create Machine with no request of its own, so the field would need a rule for each; a client that wants a fact about a disk keeps it by the disk's identifier, which it chose.

## Consequences

- A client reads its facts back from Inspect or List with the Machine, and a repeat of a create it lost the answer to returns them.
- A Machine's record, and a snapshot's, hold one more map, absent from those written before this decision and read as none.
- A client that needs to change an annotation creates another Machine or keeps the changed fact itself; micad offers no update.
- micad holds up to 16 KiB more per Machine and per snapshot, and copies it into every Inspect and List answer.

## Signs the decision was wrong

- Clients need to change an annotation on a live Machine, which would be an update call and a rule for its race with a repeat of Create Machine.
- 16 KiB is too small for the facts clients keep, or large enough that List answers are a cost to a node holding many Machines.
- Clients need a fact about a disk beside the Machine's.
- A client puts a secret in an annotation, which the node's database and every Inspect then hold.
