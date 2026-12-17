# Runtime API Conformance

Which `runtimeapitest` scenario checks each numbered requirement of `mvmd.runtime.v1alpha2`, release 2, and what no scenario checks. The requirements are `docs/architecture/runtime-api.md`; a number here is its `[RA-<n>]` tag there.

A scenario is the exported function of that name in `lib/runtimeapi/v1alpha2/runtimeapitest`, which `Run` runs. The "Not checked" column was read from the scenarios' assertions; an implementation answers for it by its own tests. A scenario that a capability gates checks, on a node without it, that the call is refused as unsupported.

| ID | Requirement | Scenario | Not checked |
| --- | --- | --- | --- |
| RA-1 | Scope and version: The API models Machines | none | A rule of the specification itself, which no answer of a node shows |
| RA-2 | Scope and version: It names nothing of its client | none | A rule of the specification itself, which no answer of a node shows |
| RA-3 | Scope and version: The version is `v1alpha2` | none | A rule of the specification itself, which no answer of a node shows |
| RA-4 | Scope and version: Encoding and transport | none | A rule of the specification itself, which no answer of a node shows |
| RA-5 | Scope and version: Rule for changing the version | none | A rule of the specification itself, which no answer of a node shows |
| RA-6 | Scope and version: Versions in service | `Version` | A version other than `v1alpha1` |
| RA-7 | Scope and version: Requirement numbers | none | A rule of the specification itself, which no answer of a node shows |
| RA-8 | Scope and version: The conformance test and the implementations | none | A rule of the specification itself, which no answer of a node shows |
| RA-9 | Scope and version: Releases | `Info` (a release of 1 or more) | That a node of a release holds every addition up to it: each addition's own scenario checks the addition, not the number |
| RA-10 | Scope and version: Deprecation | none | All of it; no release so far deprecates anything |
| RA-11 | Calling rules: Identity | `CreateRepeat`, `Disks`, `Snapshots` | The exec record's identifier |
| RA-12 | Calling rules: The form of a Machine identifier | `MachineIdentifier` | Restore's refusal of the same forms |
| RA-13 | Calling rules: Snapshot and exec identifiers have no form beyond non-empty | none | All of it: the suite does not reach it yet (#1172) |
| RA-14 | Calling rules: Request ID | `CreateRepeat`, `Disks` (create disk), `Snapshots` (snapshot, restore) | Exec's; that a request ID is remembered for as long as its object exists |
| RA-15 | Calling rules: State-targeting calls need no request ID | `Lifecycle`, `Disks` (attach, detach) | Resize disk, Set resources |
| RA-16 | Calling rules: Outcome kinds | Every scenario that refuses, by the kind | `EXHAUSTED` and `FAILED` |
| RA-17 | Calling rules: An unknown outcome is not an API result | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-18 | Calling rules: An accepted call runs to its end, within a bound | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-19 | Calling rules: A repeat while the first call runs waits | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-20 | Calling rules: A guest file path is absolute | none | All of it: the suite does not reach it yet (#1172) |
| RA-21 | Calling rules: Reads are never state | `Lifecycle` (an inspect repeated) | That List and the events change nothing |
| RA-22 | Machine states: Created | `CreateRepeat`, `Lifecycle` | None found |
| RA-23 | Machine states: Running | `Lifecycle` | That the guest executes; a Running Machine whose VMM ends on its own |
| RA-24 | Machine states: Paused | `Lifecycle` | That memory is held |
| RA-25 | Machine states: Stopped | `Lifecycle` | A start that failed; the VMM's own end |
| RA-26 | Machine states: Faulted | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-27 | Machine lifecycle: Create Machine | `CreateRepeat`, `MachineIdentifier` | The OS form, disks, the ceiling, the kernel name, command, args, env, user, files, probes, policy, routed prefixes, requested addresses, annotations, `fenced`, `restart_on_boot` |
| RA-28 | Machine lifecycle: Start | `Deadline` (refused while not armed), `Lifecycle` | A run update; the OS form; a boot that fails and its reason; `boot_timeout`; a Machine's own fence |
| RA-29 | Machine lifecycle: Stop | `Lifecycle` | The grace period and the guest's part; Faulted |
| RA-30 | Machine lifecycle: Pause | `Lifecycle` | None found |
| RA-31 | Machine lifecycle: Resume | `Lifecycle` | None found |
| RA-32 | Machine lifecycle: Snapshot | `Snapshots`, or unsupported without the capability | An OS-form Machine; a Paused one; the state after a failure |
| RA-33 | Machine lifecycle: Restore | `Snapshots`, or unsupported without the capability | The Driver, version and CPU model match; the snapshot's disks; a restore by digest; routed prefixes; `boot_timeout` |
| RA-34 | Machine lifecycle: Delete Machine | `Lifecycle`, `Disks` (the root disk removed) | Faulted; the network and the state directory |
| RA-35 | Machine lifecycle: The VMM ends on its own | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-36 | Machine lifecycle: A VMM that ends with no call asking it to is reported, and mvmd decides nothing more | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-37 | Machine lifecycle: Stop forces the guest down after a grace period the client names | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-38 | Machine lifecycle: A graceful stop asks the guest through its agent | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-39 | Machine lifecycle: Start and restore are the two ways to Running | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-40 | Machine lifecycle: Create Machine sets the entrypoint's command, environment, user and files, and the Machine keeps them | none | All of it: the suite does not reach it yet (#1172) |
| RA-41 | Machine lifecycle: Create Machine takes an OS form instead of an image, and the Machine has no agent | none | All of it: the suite does not reach it yet (#1172) |
| RA-42 | Machine lifecycle: Create Machine takes probes, and Inspect and List report their results | none | All of it: the suite does not reach it yet (#1172) |
| RA-43 | Machine lifecycle: Start waits for the guest's `Boot` | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-44 | Machine lifecycle: Snapshot holds the guest paused for its duration | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-45 | Machine lifecycle: Delete | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-46 | Machine lifecycle: Machine creation does not boot | `CreateRepeat` (a created Machine is Created) | That nothing boots |
| RA-47 | Host directory: A Machine may share one directory of its node's host | none | All of it: the suite does not reach it yet (#1172) |
| RA-48 | Disks and resources: Create disk | `Disks` | ext4, `contents`, `from_snapshot_id` |
| RA-49 | Disks and resources: List disks | `Disks` | Each disk's filesystem |
| RA-50 | Disks and resources: Delete disk | `Disks` | None found |
| RA-51 | Disks and resources: Read disk | none | All of it: the suite does not reach it yet (#1172) |
| RA-52 | Disks and resources: Create disk from a stream | none | All of it: the suite does not reach it yet (#1172) |
| RA-53 | Disks and resources: Snapshot disk | none | All of it: the suite does not reach it yet (#1172) |
| RA-54 | Disks and resources: List disk snapshots | none | All of it: the suite does not reach it yet (#1172) |
| RA-55 | Disks and resources: Delete disk snapshot | none | All of it: the suite does not reach it yet (#1172) |
| RA-56 | Disks and resources: Resize disk | none | All of it: the suite does not reach it yet (#1172) |
| RA-57 | Disks and resources: Attach disk | `Disks` (a Created Machine), or unsupported without the hotplug capability | A Running Machine and the guest's find; read-only; a mount path; the OS form; a Paused Machine |
| RA-58 | Disks and resources: Detach disk | `Disks` (a Created Machine) | A Running Machine and the guest's release; a Paused Machine |
| RA-59 | Disks and resources: Set resources | none | All of it: the suite does not reach it yet (#1172) |
| RA-60 | Disks and resources: A disk made by Create disk is attached like any disk the node holds | none | All of it: the suite does not reach it yet (#1172) |
| RA-61 | Disks and resources: A disk has a filesystem, and an attachment may name where it is mounted | none | All of it: the suite does not reach it yet (#1172) |
| RA-62 | Disks and resources: A disk has at most one holder on this node, readers included | `Disks` (another Machine's attach refused) | Readers |
| RA-63 | Disks and resources: A disk is read, and made from a stream, by extents and a digest | none | All of it: the suite does not reach it yet (#1172) |
| RA-64 | Disks and resources: A disk snapshot is a file beside the disks, and a disk made from one is a copy of it | none | All of it: the suite does not reach it yet (#1172) |
| RA-65 | Disks and resources: A disk only grows, and the guest grows its filesystem | none | All of it: the suite does not reach it yet (#1172) |
| RA-66 | Disks and resources: A disk file belongs to the Machine that holds it | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-67 | Disks and resources: On a Running Machine the guest takes part in both | none | All of it: the suite does not reach it yet (#1172) |
| RA-68 | Disks and resources: A snapshot and a restore carry the Machine's disks | none | All of it: the suite does not reach it yet (#1172) |
| RA-69 | Disks and resources: A restart does not leave a half-done attach reported as attached | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-70 | Disks and resources: Resize names a target, not a delta | none | All of it: the suite does not reach it yet (#1172) |
| RA-71 | Disks and resources: A failed live resize can leave the VMM ahead of the record | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-72 | Disks and resources: A Machine has a resource ceiling, the most a live resize of it reaches | none | All of it: the suite does not reach it yet (#1172) |
| RA-73 | Network policy: Empty is closed | none | All of it: the suite does not reach it yet (#1172) |
| RA-74 | Network policy: Allow only, order-free | none | All of it: the suite does not reach it yet (#1172) |
| RA-75 | Network policy: Replies are implied | none | All of it: the suite does not reach it yet (#1172) |
| RA-76 | Network policy: Two Machines on one node | none | All of it: the suite does not reach it yet (#1172) |
| RA-77 | Network policy: Invalid is rejected | none | All of it: the suite does not reach it yet (#1172) |
| RA-78 | Network policy: Both families | none | All of it: the suite does not reach it yet (#1172) |
| RA-79 | Network policy: A Machine created with `restart_on_boot` is started again at the first arming in a new boot | none | All of it: the suite does not reach it yet (#1172) |
| RA-80 | Network policy: A Machine carries the annotations its client sets at create | none | All of it: the suite does not reach it yet (#1172) |
| RA-81 | Network policy: A Machine can be created with the addresses it asks for | none | All of it: the suite does not reach it yet (#1172) |
| RA-82 | Network policy: A Machine owns up to four routed prefixes besides its addresses | none | All of it: the suite does not reach it yet (#1172) |
| RA-83 | Network policy: Neighbour discovery is not policy | none | All of it: the suite does not reach it yet (#1172) |
| RA-84 | Network policy: DNS | none | All of it: the suite does not reach it yet (#1172) |
| RA-85 | Network policy: A snapshot carries no policy | none | All of it: the suite does not reach it yet (#1172) |
| RA-86 | Network policy: Adding to it | none | All of it: the suite does not reach it yet (#1172) |
| RA-87 | Observation: Runtime info | `Info` | The CPU model, the limits, the boot sets, the Machine prefixes, the orphaned supervisors and the capacity's four totals |
| RA-88 | Observation: Inspect | `Lifecycle` | `fenced`, `fence_lapsed_at`, the addresses and the policy |
| RA-89 | Observation: List | `Lifecycle`, `MachineIdentifier` | The order |
| RA-90 | Observation: Events | `Events` | Probe, deadline, Driver and orphaned supervisor events |
| RA-91 | Observation: The capacity is four totals the node measures at each call | none | All of it: the suite does not reach it yet (#1172) |
| RA-92 | Observation: The capacity also states a bound the configuration sets | `Info` (`machines`) | `machine_limit`, and the refusal once it is reached |
| RA-93 | Observation: The Machine prefixes are the ones the node assigns addresses from | none | All of it: the suite does not reach it yet (#1172) |
| RA-94 | Observation: A Driver's limits are the most of a Machine it accepts | none | All of it: the suite does not reach it yet (#1172) |
| RA-95 | Observation: A Driver's CPU model is the value Restore compares a snapshot's CPU model with | none | All of it: the suite does not reach it yet (#1172) |
| RA-96 | Observation: A supervisor no record holds is reported and left running | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-97 | Observation: A Machine reports the user its entrypoint runs as | none | All of it: the suite does not reach it yet (#1172) |
| RA-98 | Observation: Events are resumable and not the source of truth | `Events` | Events the node no longer holds |
| RA-99 | Observation: One ordered sequence | `Events` | A reader too slow for what is held; a sequence equal to the latest waiting for the next event |
| RA-100 | Observation: What is emitted | `Events` (state changes and a deletion) | Deadline, probe and Driver events; that a repeated delete emits nothing |
| RA-101 | Guest access: Exec | none | All of it: the suite does not reach it yet (#1172) |
| RA-102 | Guest access: Read exec output | none | All of it: the suite does not reach it yet (#1172) |
| RA-103 | Guest access: Read file | none | All of it: the suite does not reach it yet (#1172) |
| RA-104 | Guest access: Write file | none | All of it: the suite does not reach it yet (#1172) |
| RA-105 | Guest access: Patch file | none | All of it: the suite does not reach it yet (#1172) |
| RA-106 | Guest access: List | none | All of it: the suite does not reach it yet (#1172) |
| RA-107 | Guest access: Search | none | All of it: the suite does not reach it yet (#1172) |
| RA-108 | Guest access: Write exec input | none | All of it: the suite does not reach it yet (#1172) |
| RA-109 | Guest access: Resize terminal | none | All of it: the suite does not reach it yet (#1172) |
| RA-110 | Guest access: Signal | none | All of it: the suite does not reach it yet (#1172) |
| RA-111 | Guest access: Console | none | All of it: the suite does not reach it yet (#1172) |
| RA-112 | Guest access: The console is a bidirectional byte stream, and a session is not an accepted call | none | All of it: the suite does not reach it yet (#1172) |
| RA-113 | Guest access: Output of the console before a session opened is not replayed | none | All of it: the suite does not reach it yet (#1172) |
| RA-114 | Guest access: An exec runs a command as the Machine's entrypoint is run | none | All of it: the suite does not reach it yet (#1172) |
| RA-115 | Guest access: An exec may ask for an input and a time limit | none | All of it: the suite does not reach it yet (#1172) |
| RA-116 | Guest access: An exec may run on a terminal, and a Machine reports what its Guest Agent serves | none | All of it: the suite does not reach it yet (#1172) |
| RA-117 | Guest access: Exec is at most once per request ID | none | All of it: the suite does not reach it yet (#1172) |
| RA-118 | Guest access: An exec record that mvmd cannot read back is that exec's alone | none | All of it: the suite does not reach it yet (#1172) |
| RA-119 | Guest access: `tail_bytes` starts a read near the end, and `entrypoint` is how a workload's output is read | none | All of it: the suite does not reach it yet (#1172) |
| RA-120 | Guest access: Exec output is read separately from starting the command | none | All of it: the suite does not reach it yet (#1172) |
| RA-121 | Guest access: A listing and a search are streams, and no result is bounded by a message | none | All of it: the suite does not reach it yet (#1172) |
| RA-122 | Guest access: The pattern of Search is the Guest Agent's glob | none | All of it: the suite does not reach it yet (#1172) |
| RA-123 | Guest access: File content moves in chunks | none | All of it: the suite does not reach it yet (#1172) |
| RA-124 | Guest access: A write and a patch may name the owner of what they create | none | All of it: the suite does not reach it yet (#1172) |
| RA-125 | Guest access: Patch carries a precondition and a postcondition | none | All of it: the suite does not reach it yet (#1172) |
| RA-126 | Images: Pull image | none | All of it: the suite does not reach it yet (#1172) |
| RA-127 | Images: List images | `Images` | None found |
| RA-128 | Images: Remove image | none | All of it: the suite does not reach it yet (#1172) |
| RA-129 | Images: An image reports its size and the time it was stored | none | All of it: the suite does not reach it yet (#1172) |
| RA-130 | Images: A pull takes an OCI image or a Docker v2 schema 2 one | none | All of it: the suite does not reach it yet (#1172) |
| RA-131 | Images: A reference names a digest, never a tag | none | All of it: the suite does not reach it yet (#1172) |
| RA-132 | Images: An image becomes visible only after conversion and integrity verification finish | none | All of it: the suite does not reach it yet (#1172) |
| RA-133 | Images: Remove identifies an image by its digest | none | All of it: the suite does not reach it yet (#1172) |
| RA-134 | Images: Remove refuses an image in use, with precondition failed | none | All of it: the suite does not reach it yet (#1172) |
| RA-135 | Images: Remove unlists, then reclaims only what no listed image reaches | none | All of it: the suite does not reach it yet (#1172) |
| RA-136 | Images: A boot checks the image | none | All of it: the suite does not reach it yet (#1172) |
| RA-137 | Boot sets: Add boot set | none | All of it: the suite does not reach it yet (#1172) |
| RA-138 | Boot sets: Remove boot set | none | All of it: the suite does not reach it yet (#1172) |
| RA-139 | Boot sets: The files are streamed, kept read-only and checked at each Start | none | All of it: the suite does not reach it yet (#1172) |
| RA-140 | Boot sets: Remove is refused while a record names the set, and a Create resolving the name holds Remove off | none | All of it: the suite does not reach it yet (#1172) |
| RA-141 | Snapshots: List snapshots | `Snapshots` | The Driver, the CPU model, the kernel, the disks, the size and the time |
| RA-142 | Snapshots: Delete snapshot | `Snapshots` | A delete by digest; a snapshot a call is using |
| RA-143 | Snapshots: A snapshot is a public resource, listed for reconciliation | none | All of it: the suite does not reach it yet (#1172) |
| RA-144 | Snapshots: A snapshot reports its size and the time it was taken | none | All of it: the suite does not reach it yet (#1172) |
| RA-145 | Snapshots: Delete refuses a snapshot a call is using, with precondition failed | none | All of it: the suite does not reach it yet (#1172) |
| RA-146 | Snapshots: Delete only unlinks | none | All of it: the suite does not reach it yet (#1172) |
| RA-147 | Fencing deadline: Renew deadline | `Deadline` | None found |
| RA-148 | Fencing deadline: Inspect deadline | `Deadline` | Expired and stopped everything |
| RA-149 | Fencing deadline: Renew deadline, Inspect deadline naming a Machine | none | All of it: the suite does not reach it yet (#1172) |
| RA-150 | Fencing deadline: A Machine created `fenced` has a fence of its own | none | All of it: the suite does not reach it yet (#1172) |
| RA-151 | Fencing deadline: The client sets and changes the length | `Deadline` | None found |
| RA-152 | Fencing deadline: Renewal is idempotent and replay-safe | `Deadline` | None found |
| RA-153 | Fencing deadline: The time is counted from receipt | `Deadline` (the time left is at most the length) | The bound against the client's own clock |
| RA-154 | Fencing deadline: Renewal is acknowledged only after it is durably recorded | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-155 | Fencing deadline: Start and restore are refused while the deadline is not armed or has expired | `Deadline` (a start) | A restore; an expired deadline |
| RA-156 | Fencing deadline: When the deadline passes, mvmd stops every Machine under it by force | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-157 | Fencing deadline: Guarantee: the expiry is enforced whether or not the mvmd daemon process is running, and a VM runs at most δ past a recorded expiry | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-158 | Fencing deadline: What the guarantee covers | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-159 | Fencing deadline: The client's margin covers δ | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-160 | Fencing deadline: Across an mvmd restart, a passed deadline is never extended | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-161 | Machine lifecycle: Create Machine may name the cgroup the Machine's VMM and supervisor run in | `Cgroup` | That the supervisor and the VMM run in it and it is removed: a call cannot see it, so the daemon's own tests (`daemon/internal/supervision`) and `e2e/` check it |
| RA-162 | Machine lifecycle: A Machine records its entrypoint's end | `Cgroup` (none before a start) | A recorded end: a call cannot end the entrypoint, so the daemon's own tests (`daemon/internal/machine`) check it |

## What an implementation supplies

`Config` in `lib/runtimeapi/v1alpha2/runtimeapitest` is what the scenarios need beside the API, and its fields' comments say what each is: a connection that checks nothing on the client's side, and an image the node holds whose entrypoint runs until it is stopped. A scenario fails when a field it needs is not set, and none is skipped, since a skipped scenario still lets `go test` pass and an implementation would then pass with its requirement unchecked. `Run` needs a node whose deadline was never armed, since `Deadline` checks what such a node refuses.

The suite runs against `runtimeapifake` (`lib/runtimeapi/v1alpha2/runtimeapifake`, with its default capabilities and with none), against the daemon in process over its memory Driver (`daemon/internal/app`), and against the built daemon over Firecracker and over Cloud Hypervisor (`e2e/`, `make test-e2e`).
