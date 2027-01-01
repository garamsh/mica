# Runtime API Conformance

Which `runtimeapitest` scenario checks each numbered requirement of `mica.runtime.v1alpha2`, release 27, and what no scenario checks. The requirements are `docs/architecture/runtime-api.md`; a number here is its `[RA-<n>]` tag there.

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
| RA-10 | Scope and version: Deprecation | none | All of it; the one element deprecated so far, `NetworkPolicy.egress`, is refused (RA-213) |
| RA-11 | Calling rules: Identity | `CreateRepeat`, `Disks`, `Snapshots`, `DiskSnapshots`, `Exec` (the record names its exec) | None found |
| RA-12 | Calling rules: The form of a Machine identifier | `MachineIdentifier` | Restore's refusal of the same forms |
| RA-13 | Calling rules: Snapshot and exec identifiers have no form beyond non-empty | `Exec` (an empty exec identifier rejected) | The snapshot identifier, which `Snapshots` names itself |
| RA-14 | Calling rules: Request ID | `CreateRepeat`, `Disks` (create disk), `Snapshots` (snapshot, restore), `DiskSnapshots` (snapshot disk), `Exec` (the same exec request again) | That a request ID is remembered for as long as its object exists |
| RA-15 | Calling rules: State-targeting calls need no request ID | `Lifecycle`, `Disks` (attach, detach), `DiskResize`, `Resources` | None found |
| RA-16 | Calling rules: Outcome kinds | Every scenario that refuses, by the kind | `EXHAUSTED` and `FAILED` |
| RA-17 | Calling rules: An unknown outcome is not an API result | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-18 | Calling rules: An accepted call runs to its end, within a bound | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-19 | Calling rules: A repeat while the first call runs waits | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-20 | Calling rules: A guest file path is absolute | `Files` (empty, relative, `/` and `..` paths to write and read, a relative path to list), `RemoveFile` (the same four to remove) | Patch file's and Search's paths |
| RA-21 | Calling rules: Reads are never state | `Lifecycle` (an inspect repeated) | That List and the events change nothing |
| RA-22 | Machine states: Created | `CreateRepeat`, `Lifecycle` | None found |
| RA-23 | Machine states: Running | `Lifecycle` | That the guest executes; a Running Machine whose VMM ends on its own |
| RA-24 | Machine states: Paused | `Lifecycle` | That memory is held |
| RA-25 | Machine states: Stopped | `Lifecycle` | A start that failed; the VMM's own end |
| RA-26 | Machine states: Faulted | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-27 | Machine lifecycle: Create Machine | `CreateRepeat`, `MachineIdentifier`, `Resources` (the ceiling a Machine created with none has), `MachineFence` (`fenced`), `CreateFields`, `Probes`, `BootSets` (the OS form) | The kernel name, args, policy |
| RA-28 | Machine lifecycle: Start | `Deadline` (refused while not armed), `Lifecycle` | A run update; the OS form; a boot that fails and its reason; `boot_timeout`; a Machine's own fence |
| RA-29 | Machine lifecycle: Stop | `Lifecycle` | The grace period and the guest's part; Faulted |
| RA-30 | Machine lifecycle: Pause | `Lifecycle` | None found |
| RA-31 | Machine lifecycle: Resume | `Lifecycle` | None found |
| RA-32 | Machine lifecycle: Snapshot | `Snapshots`, `SnapshotDisks` (a Paused Machine), `HostDirectory` (a Machine with one refused), or unsupported without the capability | An OS-form Machine; the state after a failure |
| RA-33 | Machine lifecycle: Restore | `Snapshots`, `SnapshotDisks` (the snapshot's disks), `RestorePolicy` (the request's policy), or unsupported without the capability | The Driver, version and CPU model match; a restore by digest; routed prefixes; `boot_timeout` |
| RA-34 | Machine lifecycle: Delete Machine | `Lifecycle`, `Disks` (the root disk removed) | Faulted; the network and the state directory |
| RA-35 | Machine lifecycle: The VMM ends on its own | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-36 | Machine lifecycle: A VMM that ends with no call asking it to is reported, and micad decides nothing more | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-37 | Machine lifecycle: Stop forces the guest down after a grace period the client names | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-38 | Machine lifecycle: A graceful stop asks the guest through its agent | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-39 | Machine lifecycle: Start and restore are the two ways to Running | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-40 | Machine lifecycle: Create Machine sets the entrypoint's command, environment, user and files, and the Machine keeps them | `CreateFields` | That the guest runs the command with the env, user and files; args; the env applied over the image's |
| RA-41 | Machine lifecycle: Create Machine takes an OS form instead of an image, and the Machine has no agent | `BootSets` | The command line's length bound; that the guest boots the set's files with the line; Attach, Detach and Resize disk of its disks; Read exec output, Signal exec, the file API and Set resources refused |
| RA-42 | Machine lifecycle: Create Machine takes probes, and Inspect and List report their results | `Probes` | Results a guest sends (`PASSING`, `FAILING`) and their events; a Paused Machine's held results; a probe kept by a snapshot and a restore |
| RA-43 | Machine lifecycle: Start waits for the guest's `Boot` | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-44 | Machine lifecycle: Snapshot holds the guest paused for its duration | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-45 | Machine lifecycle: Delete | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-46 | Machine lifecycle: Machine creation does not boot | `CreateRepeat` (a created Machine is Created) | That nothing boots |
| RA-47 | Host directory: A Machine may share one directory of its node's host | `HostDirectory`, or a failed precondition on a node without the capability | A path whose links resolve outside the root, the root itself, a directory owned by root or held by micad's state, and one inside or containing another Machine's; an OS-form Machine; the check again at Start; that the guest sees the directory: the daemon's own tests (`daemon/internal/hostdir`, `daemon/internal/machine`) check these |
| RA-48 | Disks and resources: Create disk | `Disks` | `contents`; that an ext4 disk holds a filesystem |
| RA-49 | Disks and resources: List disks | `Disks` | Each disk's filesystem |
| RA-50 | Disks and resources: Delete disk | `Disks` | None found |
| RA-51 | Disks and resources: Read disk | `DiskStreams` | A disk snapshot read and its hold; the idle timeout; a disk being deleted, resized, snapshotted or read |
| RA-52 | Disks and resources: Create disk from a stream | `DiskStreams` | A second start, a message after the digest, the 16 TiB bound; the identifier under other parameters |
| RA-53 | Disks and resources: Snapshot disk | `DiskSnapshots` | A disk a Machine holds; a Faulted holder; the copy's content |
| RA-54 | Disks and resources: List disk snapshots | `DiskSnapshots` | The bytes each snapshot's file occupies |
| RA-55 | Disks and resources: Delete disk snapshot | `DiskSnapshots` | A snapshot a call is using |
| RA-56 | Disks and resources: Resize disk | `DiskResize` (a Running holder on a Driver with the hotplug capability) | That the guest sees the new size; a read-only attachment; a Paused holder; the OS form |
| RA-57 | Disks and resources: Attach disk | `Disks` (a Created Machine), or unsupported without the hotplug capability | A Running Machine and the guest's find; read-only; a mount path; the OS form; a Paused Machine |
| RA-58 | Disks and resources: Detach disk | `Disks` (a Created Machine) | A Running Machine and the guest's release; a Paused Machine |
| RA-59 | Disks and resources: Set resources | `Resources` | That the guest brings the vCPUs online; a live CPU change; the Driver's limits; the OS form |
| RA-60 | Disks and resources: A disk made by Create disk is attached like any disk the node holds | `CreateFields` (with the disk hotplug capability) | Restore; a root disk name a client's disk already has |
| RA-61 | Disks and resources: A disk has a filesystem, and an attachment may name where it is mounted | `CreateFields` (with the disk hotplug capability: the mount path kept, and refused on a disk with no ext4) | That the guest mounts the disk, and read-only |
| RA-62 | Disks and resources: A disk has at most one holder on this node, readers included | `Disks` (another Machine's attach refused) | Readers |
| RA-63 | Disks and resources: A disk is read, and made from a stream, by extents and a digest | `DiskStreams` | That a hole in the file reads as zeros, apart from the digest |
| RA-64 | Disks and resources: A disk snapshot is a file beside the disks, and a disk made from one is a copy of it | `DiskSnapshots` (a disk made from a snapshot has its filesystem and outlives it) | That the file is a reflink or a sparse copy beside the disks |
| RA-65 | Disks and resources: A disk only grows, and the guest grows its filesystem | `DiskResize` | That the guest grows the filesystem |
| RA-66 | Disks and resources: A disk file belongs to the Machine that holds it | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-67 | Disks and resources: On a Running Machine the guest takes part in both | `RunningDisks`, or unsupported without the hotplug capability | A disk the guest has claimed, a guest that cannot find the disk or does not answer, and a detach retried after the guest released it: a call cannot make them happen, so the daemon's own tests and `e2e/` (`disk_mount_test.go`) check them |
| RA-68 | Disks and resources: A snapshot and a restore carry the Machine's disks | `SnapshotDisks` (the disk resize part with that capability) | A disk not held by the node, and one whose modification time alone changed |
| RA-69 | Disks and resources: A restart does not leave a half-done attach reported as attached | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-70 | Disks and resources: Resize names a target, not a delta | `DiskResize`, `Resources` (the same size or target again) | None found |
| RA-71 | Disks and resources: A failed live resize can leave the VMM ahead of the record | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-72 | Disks and resources: A Machine has a resource ceiling, the most a live resize of it reaches | `Resources` | A ceiling given at create; the Driver's limits |
| RA-73 | Network policy: Empty is closed | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-74 | Network policy: Allow only, order-free | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-75 | Network policy: Replies are implied | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-76 | Network policy: Two Machines on one node | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-77 | Network policy: Invalid is rejected | `NetworkPolicy` (ports on an ICMP rule) | Every other invalid policy |
| RA-78 | Network policy: Both families | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-79 | Network policy: A Machine created with `restart_on_boot` is started again at the first arming in a new boot | `CreateFields` (reported by Inspect and List) | The restart at the first arming in a new boot: a call cannot make it happen, so the daemon's own tests and `e2e/` check it |
| RA-80 | Network policy: A Machine carries the annotations its client sets at create | `CreateFields` | The 16 KiB bound; a snapshot and a restore carrying them; a repeat with other annotations |
| RA-81 | Network policy: A Machine can be created with the addresses it asks for | `CreateFields` (a bad form on any node; an address given, and the network address refused, inside a node's Machine prefix for IPv4) | IPv6; the broadcast address; conflicts; a node that serves no family |
| RA-82 | Network policy: A Machine owns up to four routed prefixes besides its addresses | `CreateFields` (host bits set refused on any node; a prefix kept inside a node's Machine prefix for IPv4) | The length bounds, overlaps and conflicts; IPv6; the routing itself |
| RA-83 | Network policy: Neighbour discovery is not policy | none | All of it: a call cannot see what a Machine's tap passes, so the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it |
| RA-84 | Network policy: DNS | none | All of it: a call cannot see what a Machine's tap passes, so `e2e/` (`TestE2E_WithNoGatewayAMachineReachesNothingAndNoPolicyOpensAWayOut` and the gateway's tests) checks it |
| RA-85 | Network policy: A snapshot carries no policy | `RestorePolicy`; without the snapshot capability `Snapshots` checks the refusal | The new address, on a node that gives Machines none (the fake) |
| RA-86 | Network policy: Adding to it | `NetworkPolicy` (an operation that replaces a policy) | Name-based rules and a client-chosen address, which do not exist yet |
| RA-87 | Observation: Runtime info | `Info`, `EventRetention` (the event retention) | The CPU model, the limits, the boot sets, the Machine prefixes, the orphaned supervisors, the capacity's four totals and each Driver's Guest Agent digest |
| RA-88 | Observation: Inspect | `Lifecycle`, `MachineFence` (`fenced`) | `fence_lapsed_at`, the addresses and the policy |
| RA-89 | Observation: List | `Lifecycle`, `MachineIdentifier` | The order |
| RA-90 | Observation: Events | `Events` | Probe, deadline, Driver and orphaned supervisor events |
| RA-91 | Observation: The capacity is four totals the node measures at each call | `RuntimeFigures` | That the figures are measured at each call and are the host's |
| RA-92 | Observation: The capacity also states a bound the configuration sets | `Info` (`machines`) | `machine_limit`, and the refusal once it is reached |
| RA-93 | Observation: The Machine prefixes are the ones the node assigns addresses from | `RuntimeFigures` | That they are the network section's |
| RA-94 | Observation: A Driver's limits are the most of a Machine it accepts | `RuntimeFigures` (Create Machine's resources and ceiling, when the Driver states a limit) | Set resources; Restore; that a refusal is not remembered under the request ID |
| RA-95 | Observation: A Driver's CPU model is the value Restore compares a snapshot's CPU model with | `RuntimeFigures` (stated), `Snapshots` (a snapshot records it) | A Restore refused for another CPU model |
| RA-96 | Observation: A supervisor no record holds is reported and left running | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-97 | Observation: A Machine reports the user its entrypoint runs as | `CreateFields` (unset before the first start, root's 0 and 0 after it, kept by Stop) | A user other than root; a restore; a daemon restart |
| RA-98 | Observation: Events are resumable and not the source of truth | `Events`, `EventRetention` | Events the node no longer holds on the daemon, whose 1024 the suite does not emit past; the fake's tests check it with a short retention |
| RA-99 | Observation: One ordered sequence | `Events` | A reader too slow for what is held; a sequence equal to the latest waiting for the next event |
| RA-100 | Observation: What is emitted | `Events` (state changes and a deletion) | Deadline, probe and Driver events; that a repeated delete emits nothing |
| RA-101 | Guest access: Exec | `Exec`, `ExecDefaults` (the environment, working directory and user) | The 16-command bound |
| RA-102 | Guest access: Read exec output | `Exec` (after an offset, `tail_bytes`, an exec with no record) | An offset no longer held; a Stopped Machine answering from a final record |
| RA-103 | Guest access: Read file | `Files` | A link at any component; a path that is not a regular file |
| RA-104 | Guest access: Write file | `Files` | A link at the final component; a component that is no directory; a stream that breaks |
| RA-105 | Guest access: Patch file | `Files` (a file at the base digest, the expected digest and neither) | A diff that does not apply |
| RA-106 | Guest access: List | `Files` | A symlink or other entry; a directory's size |
| RA-107 | Guest access: Search | `Files` (a path that names nothing) | A path that names a file |
| RA-108 | Guest access: Write exec input | `Exec` (input by offset, a write past the length taken, a repeated close, a closed input, an exec started with none) | The 1 MiB bound; a stream to a command that has ended |
| RA-109 | Guest access: Resize terminal | `Exec` (a terminal resized, a size of 0, the `entrypoint`, an exec with no record, a command that has ended) | That the foreground process group is told |
| RA-110 | Guest access: Signal | `Exec` (SIGTERM ends a command, a number that is no signal, an exec with no record, a command that has ended) | A signal to the `entrypoint` |
| RA-111 | Guest access: Console | `Console`, or unsupported without the capability | None found |
| RA-112 | Guest access: The console is a bidirectional byte stream, and a session is not an accepted call | `Console` (refusals, two sessions at once, Pause and Resume not held off, a clean end; with `Config.ConsoleEchoes` the bytes each way) | A later message naming a Machine ignored; the end when the VMM ends the console; a failure of either side |
| RA-113 | Guest access: Output of the console before a session opened is not replayed | `Console`, with `Config.ConsoleEchoes` | On a node whose console does not echo, all of it |
| RA-203 | Guest access: Connect guest port, and its descriptor on the second socket | `GuestPort` (the refusals) | A connection to a program that listens, the ticket and the second socket, which the suite does not reach; the tests of the daemon check them. The exhausted outcome |
| RA-114 | Guest access: An exec runs a command as the Machine's entrypoint is run | `ExecDefaults` | The image's working directory and user as the default where the Machine sets none; the Machine's environment as the last Start's run update gave it |
| RA-115 | Guest access: An exec may ask for an input and a time limit | `Exec` (an input, a time limit ending a command with SIGKILL) | The 16 commands at once and the 17th refused as exhausted |
| RA-116 | Guest access: An exec may run on a terminal, and a Machine reports what its Guest Agent serves | `Exec` (a command on a terminal where the agent serves `terminal/v1`, refused where it does not) | `TERM`, which the request gives in `env` |
| RA-117 | Guest access: Exec is at most once per request ID | `Exec` (a repeat of a request runs the command once) | A command cut short when its Machine stops |
| RA-118 | Guest access: An exec record that micad cannot read back is that exec's alone | none | All of it: a call cannot make micad lose an exec record, so the daemon's own tests (`daemon/internal/machine`) check it |
| RA-119 | Guest access: `tail_bytes` starts a read near the end, and `entrypoint` is how a workload's output is read | `Exec` (`tail_bytes`, with an offset rejected) | The `entrypoint` record |
| RA-120 | Guest access: Exec output is read separately from starting the command | `Exec` (a read resumed after an offset, a read again once the command has ended) | A read cut by a reset |
| RA-121 | Guest access: A listing and a search are streams, and no result is bounded by a message | `Files` (entries and matches gathered across the messages) | A result longer than one message; a read cut by a reset |
| RA-122 | Guest access: The pattern of Search is the Guest Agent's glob | `Files` (`*`, `**` and `{a,b}`, and an unclosed group refused) | `?` and `[ab]` |
| RA-123 | Guest access: File content moves in chunks | `Files` (a write in chunks, a read returned whole) | A stream that breaks |
| RA-124 | Guest access: A write and a patch may name the owner of what they create | `Files` (the owner 4294967295 refused) | An owner given and applied; the refusal on a Machine that reports no entrypoint user |
| RA-125 | Guest access: Patch carries a precondition and a postcondition | `Files` (a file at the base digest patched, at the expected digest unchanged, at neither refused) | None found |
| RA-126 | Images: Pull image | `PullImage` | The conversion |
| RA-127 | Images: List images | `Images` | None found |
| RA-128 | Images: Remove image | `RemoveImage` | An image unlisted and its files reclaimed: the suite keeps the one image it is given |
| RA-129 | Images: An image reports its size and the time it was stored | `Images` | None found |
| RA-130 | Images: A pull takes an OCI image or a Docker v2 schema 2 one | `PullDockerImage` | A Docker manifest list; the config's and the layers' Docker types each on their own: `daemon/internal/ociregistry` checks them |
| RA-131 | Images: A reference names a digest, never a tag | `PullImage` | None found |
| RA-132 | Images: An image becomes visible only after conversion and integrity verification finish | `PullImage` (a failed pull lists nothing) | A failure after conversion; integrity verification |
| RA-133 | Images: Remove identifies an image by its digest | `RemoveImage` (an empty digest, a digest the node does not hold) | None found |
| RA-134 | Images: Remove refuses an image in use, with precondition failed | `RemoveImage` (a Machine referencing it) | A snapshot referencing it; a Create in flight |
| RA-135 | Images: Remove unlists, then reclaims only what no listed image reaches | `PullImage` (Remove unlists) | Reclaiming what no listed image reaches |
| RA-136 | Images: A boot checks the image | none | All of it: a call cannot change an image the node holds, so the daemon's own tests and `e2e/` check it |
| RA-137 | Boot sets: Add boot set | `BootSets` | Kept across a restart |
| RA-138 | Boot sets: Remove boot set | `BootSets` | That the files are deleted |
| RA-139 | Boot sets: The files are streamed, kept read-only and checked at each Start | `BootSets` (a file not its digest refused, an added set an OS form names) | Kept read-only; the check of both files at each Start |
| RA-140 | Boot sets: Remove is refused while a record names the set, and a Create resolving the name holds Remove off | `BootSets` (a record in Created and Stopped) | A Create resolving the name holding Remove off |
| RA-141 | Snapshots: List snapshots | `Snapshots` | The Driver, the CPU model, the kernel, the disks, the size and the time |
| RA-142 | Snapshots: Delete snapshot | `Snapshots` | A delete by digest; a snapshot a call is using |
| RA-143 | Snapshots: A snapshot is a public resource, listed for reconciliation | `Snapshots` (List snapshots reports the snapshot taken) | None found |
| RA-144 | Snapshots: A snapshot reports its size and the time it was taken | `Snapshots` (the time it was taken) | The size: the in-process daemon's memory store holds no file, so `e2e/` checks it |
| RA-145 | Snapshots: Delete refuses a snapshot a call is using, with precondition failed | none | All of it: a call cannot hold a snapshot in use for the suite to see, so the daemon's own tests (`daemon/internal/machine`) check it |
| RA-146 | Snapshots: Delete only unlinks | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-147 | Fencing deadline: Renew deadline | `Deadline` | None found |
| RA-148 | Fencing deadline: Inspect deadline | `Deadline` | Expired and stopped everything |
| RA-149 | Fencing deadline: Renew deadline, Inspect deadline naming a Machine | `MachineFence` | The renewal number and length rules for a Machine's fence |
| RA-150 | Fencing deadline: A Machine created `fenced` has a fence of its own | `MachineFence` | A lapse, which ends only that Machine's VMM |
| RA-151 | Fencing deadline: The client sets and changes the length | `Deadline` | None found |
| RA-152 | Fencing deadline: Renewal is idempotent and replay-safe | `Deadline` | None found |
| RA-153 | Fencing deadline: The time is counted from receipt | `Deadline` (the time left is at most the length) | The bound against the client's own clock |
| RA-154 | Fencing deadline: Renewal is acknowledged only after it is durably recorded | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-155 | Fencing deadline: Start and restore are refused while the deadline is not armed or has expired | `Deadline` (a start) | A restore; an expired deadline |
| RA-156 | Fencing deadline: When the deadline passes, micad stops every Machine under it by force | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-157 | Fencing deadline: Guarantee: the expiry is enforced whether or not the micad daemon process is running, and a VM runs at most δ past a recorded expiry | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-158 | Fencing deadline: What the guarantee covers | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-159 | Fencing deadline: The client's margin covers δ | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-160 | Fencing deadline: Across a micad restart, a passed deadline is never extended | none | All of it: a call cannot make it happen or see it, so the daemon's own tests and `e2e/` check it |
| RA-161 | Machine lifecycle: Create Machine may name the cgroup the Machine's VMM and supervisor run in | `Cgroup` | That the supervisor and the VMM run in it and it is removed: a call cannot see it, so the daemon's own tests (`daemon/internal/supervision`) and `e2e/` check it |
| RA-162 | Machine lifecycle: A Machine records its entrypoint's end | `Cgroup` (none before a start) | A recorded end: a call cannot end the entrypoint, so the daemon's own tests (`daemon/internal/machine`) check it |
| RA-163 | Network policy: Set network policy replaces a Machine's policy | `NetworkPolicy` | A Paused and a Faulted Machine's, and the state after failure: a call cannot make a step fail, so the daemon's own tests (`daemon/internal/machine`) check them, and what the tap passes (`daemon/internal/hostnet`) |
| RA-164 | Network policy: A replaced policy is the Machine's from then on | `NetworkPolicy` (Inspect, List, the creating call's repeat) | A restart of the daemon and the connections already open: a call cannot see them, so the daemon's own tests check them |
| RA-165 | Observation: The node holds the latest `event_retention` events of its current run | `EventRetention` | A stream resumed before them on the daemon, whose 1024 the suite does not emit past; the fake's tests check it with a short retention |
| RA-166 | Calling rules: A failed attempt is remembered within a bound | none | All of it: a call cannot make a create fail, so the daemon's own tests (`daemon/internal/machine`) check it |
| RA-167 | Scope and version: From `v1beta1` on, two versions are served at once | none | All of it: one version is served until `v1beta1` |
| RA-168 | Fencing deadline: There is no mode without the deadline; a long length stands in for one | `DeadlineLength` | That a reboot unarms it: a call cannot reboot the host |
| RA-169 | Guest access: Remove file | `RemoveFile` | A link at the final component or at another; an empty directory that is removed, beyond the name a write then takes; an agent without `remove-file/v1`: the guest's own tests (`guest-agent`) and the daemon's (`daemon/internal/machine`, `daemon/internal/guestchannel`) check them |
| RA-170 | Machine lifecycle: Restore Machine may name the cgroup the restored Machine's VMM and supervisor run in | `RestoreCgroup` | That the supervisor and the VMM run in it and it is removed, and a restore whose parent is gone: a call cannot see where a process runs, so the daemon's own tests (`daemon/internal/machine`, `daemon/internal/supervision`) and `e2e/` check it |
| RA-172 | Plugin layers: A layer is found by its digest in the node's layer directory | `Layers` (a file that does not hash to its digest refused, a digest of no file not found, every call refused on a node with no layer directory) | A link, a mode, a file with no EROFS superblock, and a file changed after its first check: the daemon's own tests (`daemon/internal/layerdir`) |
| RA-173 | Plugin layers: Any number of Machines attach one layer, read-only | `Layers` (two Machines attach one layer; each reports its digest, size and filesystem UUID) | That List disks does not report it; that the guest sees the device read-only |
| RA-174 | Plugin layers: Attach layer | `Layers` (a Created and a Running Machine, a repeat, a start that keeps it, unsupported without hotplug) | A Paused or Faulted Machine; a 65th layer; a failed attach's state |
| RA-175 | Plugin layers: Detach layer | `Layers` (a merged plugin's layer refused, a free one detached, a repeat) | A failed detach's state |
| RA-176 | Plugin layers: Apply plugins | `Layers` (a layer not attached and a Created Machine refused, a service started and read as an exec, an empty list ending it) | An agent without `plugins/v1` and a plugin the guest refuses for its base: the daemon's own tests (`daemon/internal/machine`); Exec's refusal of the `service/` prefix |
| RA-177 | Plugin layers: A snapshot records its Machine's layers, and a restore attaches them | `Layers`, with the snapshot capability | None found |
| RA-178 | Plugin layers: A restart settles a Running Machine's layers | none | All of it: a call cannot restart the daemon, so the daemon's own tests and `e2e/` check it |
| RA-179 | Machine lifecycle: Start Machine may give a Created or Stopped Machine hardware | `Hardware` (given, kept by a plain start, taken away, a Running Machine refused other hardware, the root disk kept; unsupported without the capability) | A restored Machine's hardware |
| RA-180 | Pod-form Machines and containers: Create Machine has a Pod form | `PodForm` (each image-form and OS-form field refused naming it, no root disk refused, a refused create leaving no Machine, the volumes and root disk reported, no image, a repeat and a conflict, start and stop) | Inspect and List reporting `pod` for a Machine of a restarted node; the Pod form with a cgroup, disks or a network policy |
| RA-181 | Pod-form Machines and containers: A volume has a name, a medium and a size | `PodForm` (a name that is no label, a name twice, a medium that is neither, a memory volume reported with its size) | More than 64 volumes; a volume of a name of 63 characters |
| RA-182 | Pod-form Machines and containers: Create container | `Containers` (a Created Machine and an image-form Machine refused as precondition failed, a name, Kubernetes name, digest, mount and capability that break the form each refused, an image the node lacks not found, a refused create leaving no container, the same request again, another request under the name a conflict, the probes' results naming the container) | A request over a limit (65 capabilities, 65 mounts, a name over 128 characters); limits and writable layer size taking effect |
| RA-183 | Pod-form Machines and containers: Start container | `Containers` (a container the Machine lacks not found, start of a Created and of a Running container, start of an Exited one refused except one a VM ended under, the start and end times) | Start on a Machine that is not Running; the root over the image's disk being read-only |
| RA-184 | Pod-form Machines and containers: Stop container | `Containers` (SIGTERM ending the process, a signal that is none refused, an absent container not found, stopping an Exited container) | A grace period that runs out and the kill that follows; stopping a Created container; a negative grace period |
| RA-185 | Pod-form Machines and containers: Delete container | `Containers` (a Running container refused, an Exited one deleted, a repeat succeeding, the report without it, a container of a Stopped Machine) | The root and probe results being removed |
| RA-186 | Pod-form Machines and containers: A Machine reports its containers | `Containers` (name, Kubernetes name, digest, state, exit and times, as each call answers) | The sort order of more than two containers |
| RA-187 | Pod-form Machines and containers: `container` names the container a call reaches | `Containers` (Exec, Read file, Write file and Apply plugins in a container and in the guest's root, a container the Machine lacks not found, a container of an image-form Machine rejected, Exec in a container that is not running precondition failed) | Read exec output, Signal, Write exec input, Resize terminal, Patch file, Remove file, List and Search with a container; Apply plugins in a Running container |
| RA-188 | Pod-form Machines and containers: In a container, `entrypoint` is the container's process | `Containers` (the entrypoint of an Exited container read as its end) | Signal to `entrypoint` of a container and of the guest's root |
| RA-189 | Pod-form Machines and containers: A container whose VM ended under it exited 255 | `Containers` (a Machine stopped under a Running container) | A VMM that ends on its own; a container that had ended keeping its record |
| RA-190 | Pod-form Machines and containers: A snapshot of a Pod-form Machine keeps its containers | `Containers`, with the snapshot capability (the restored Machine's name, Kubernetes name, digest, state and volumes) | An exited container in a snapshot; the process of a restored container |
| RA-191 | Pod-form Machines and containers: A container may ask for no new privileges and a read-only root | `Containers` (a create that sets both is taken) | The guest's behaviour: that the process has `no_new_privs` and the root cannot be written |
| RA-192 | Pod-form Machines and containers: A Pod-form Machine may have an image volume | `PodForm` (an image volume with no digest, with a size, a digest on a disk volume, and an image the node lacks refused; one of the node's image reported with its digest) | That a container sees the image's files read-only at its mount; a snapshot and restore carrying the volume; the node's hold on the image |
| RA-193 | Pod-form Machines and containers: A Pod-form Machine may share one PID namespace | `PodForm` (the create that sets it, the Machine reporting it, a repeat that differs refused as a conflict) | That the containers' processes see one another |
| RA-194 | Pod-form Machines and containers: A container's capabilities are the set it names, or the guest's default | `Containers` (a create with `capabilities_set` and no names is taken) | What the guest keeps for each form of the field |
| RA-211 | Pod-form Machines and containers: A container and a command take the additional groups they name | `Containers` (a create that names them, root's among them, is taken) | The groups the process has: a suite cannot boot a guest; the tests of the Guest Agent and the Kubernetes end-to-end test check them |
| RA-195 | Images: Pull image may carry registry credentials | `PullImage` (a malformed credential refused without repeating its secret; credentials for another registry leave the pull succeeding; no response of the scenario holds the secret) | That a registry that asks for credentials is given the ones named for it, that a pull with other credentials or none is not served an image another pull's credentials made present until the registry allows it, and that none is logged or recorded: an implementation answers for those by its own tests |
| RA-196 | Pod-form Machines and containers: A container whose VM ended under it starts again on its writable layer | `Containers` (a file written in a container read back after the Machine stopped and started and the container started again, the exit cleared, a container that ended in a running VM still refused) | That Delete container removes the layer; a Created container the Machine ended |
| RA-197 | Machine lifecycle: Inspect and List report the version of the VMM a Machine runs in | `Lifecycle` (empty before the first start and after a stop, the Driver's after a start) | That it stays at the version the Machine was started or restored in when the node is upgraded under it: a call cannot upgrade a node, so an implementation answers for that by its own tests |
| RA-198 | Pod-form Machines and containers: A Pod-form Machine may have a claim volume | `Claims` (a claim with no capacity, with no path, with a path that is not absolute, and a path on another medium refused; a Machine started with one reporting its path) | What a container sees of the volume, the group and mode of its top directory, growth, and each refusal of a claim's content: an implementation answers for those by its own tests |
| RA-199 | Pod-form Machines and containers: A claim's disk has one writer and is written out when the Machine stops running | `Claims` (a second Machine refused on the claim of a Running one and started once that is stopped; a snapshot of a Running Machine refused, of the Paused one taken) | That the containers' writes are in the disk after a pause and a stop, and that a pause that cannot write them out fails |
| RA-200 | Pod-form Machines and containers: A restore takes a claim only as its snapshot recorded it | `Claims`, with the snapshot capability (a restore on the claim taken once; a second, and one naming a volume the snapshot has not, refused naming the volume) | A disk that is another claim's |
| RA-201 | Guest access: A command may be held for the client that follows its output | `Exec` (a held command's 40 MiB read whole by a client that comes 2 seconds late) | A Guest Agent without the feature, a read cut by a reset, and the 4 hours without a read |
| RA-202 | Observation: A Driver lists the other VMM versions whose snapshots it restores | None | Nothing: a suite cannot save a VM under another VMM version. `TestE2E_AVMSavedUnderAnEarlierVMMIsRestoredAfterTheUpgrade` of `e2e/` checks it on both Drivers |
| RA-204 | Guest access: A command may run in a process group of its own | `Exec` (a command with a group ended by a signal, or refused without the feature) | What the group holds after the command ended, the 192 at once, that they take none of the 16 places, and the reading of a start's answer |
| RA-212 | Guest access: A restored Machine answers for the commands of its snapshot | `RestoredCommands` (output, input and a signal, with the source Machine gone) | A terminal's resize, a command in a container, two Machines of one snapshot, and the refusals while the Machine is Paused or has ended |
| RA-213 | Network policy: No policy opens a way out of a Machine | `NetworkPolicy` (Create Machine and Set network policy refuse an egress rule, and the policy in effect stays) | Restore's refusal; what a Machine's tap passes, which a call cannot see: the daemon's own tests (`daemon/internal/hostnet`) and `e2e/` check it; the rules of a record of an earlier release (`daemon/internal/boltstore`) |
| RA-205 | Images: Get image pull | `PullDockerImage` (nothing for a digest no pull runs for, and an empty digest refused) | How far a running pull is: a suite cannot hold a pull running |
| RA-206 | Shared memory: Attach and Detach shared memory | `SharedMemory`, or unsupported without the capability | An older Guest Agent or VMM, the node's limit and the host's memory, a program that maps the memory at a detach |
| RA-207 | Shared memory: Open shared memory | `SharedMemory` (a ticket and an offset; the run and the memory, before and after a detach and an attach; refused for a Created Machine and one with none) | The descriptor, which the tests of the daemon check, and a micad that lost the directory |
| RA-208 | Shared memory: The memory is new and empty at each start and each restore | `SharedMemory` (the size after a start and a restore) | That it is empty and freed; a restore on a node without the capability |
| RA-209 | Plugin layers: A plugin's service may be started again when it ends | `Layers` (a service that asks for it is taken and runs) | The start after an end and its waits, which the tests of the Guest Agent check |

## What an implementation supplies

`Config` in `lib/runtimeapi/v1alpha2/runtimeapitest` is what the scenarios need beside the API, and its fields' comments say what each is: a connection that checks nothing on the client's side, an image the node holds whose entrypoint runs until it is stopped, with a Guest Agent the file calls of `Files` reach under `/tmp`, the prefix of the seven programs `Exec` and `ExecDefaults` run (`echo`, `exit`, `copy`, `wait`, `getenv`, `cwd` and `id`), a variable the image's config sets, the images `PullImage` and `PullDockerImage` pull and the schema 1 manifest the latter refuses, on a node with `CAPABILITY_HOST_DIRECTORY`, the directory `HostDirectory` shares, and, on a node with a layer directory, the two layers `Layers` attaches and a file there that does not hash to its name. A scenario fails when a field it needs is not set, and none is skipped, since a skipped scenario still lets `go test` pass and an implementation would then pass with its requirement unchecked. `Run` needs a node whose deadline was never armed, since `Deadline` checks what such a node refuses.

`PodForm` and `Containers` run only when `Config.Pods` is set, by a node that serves the Pod form and the container calls (release 10); on a node that does not serve them yet they are skipped, and RA-180 to RA-190 are unchecked there. `Claims` needs `Config.ClaimDirectory` too, an empty directory of the node's host that stands for a claim's mounted filesystem; without it RA-198 to RA-200 are unchecked.

The suite runs against `runtimeapifake` (`lib/runtimeapi/v1alpha2/runtimeapifake`, with its default capabilities, a host directory root, a layer directory and an IPv4 Machine prefix, with no capability and a layer directory, and with a short event retention), against the daemon in process over its memory Driver (`daemon/internal/app`), which states the VMM Drivers' vCPU limit, whose memory Guest runs the seven programs by name and whose configuration has a `host_directory` section and a `layers` section, and against the built daemon over Firecracker and over Cloud Hypervisor, the latter with a `host_directory` section (`e2e/`, `make test-e2e`).
