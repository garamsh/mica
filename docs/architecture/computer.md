# The Computer contract

What a client may ask of a computer, whoever the client is: the description, the session and its bindings, the rights, and the rules of version `v1beta1` ([ADR 0232](./adr/0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md), after [ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) and [ADR 0215](./adr/0215-the-session-has-a-unix-socket-binding-on-one-host-and-a-websocket-binding-over-a-network-and-webrtc-can-join-later-as-a-third-amending-adr-0118-items-13-and-18.md)). The encoding is `lib/computerapi/proto/mica/`; the comments there say what each field holds, and this file says what a computer must do. A `[CC-<n>]` tag names a requirement, and each scenario of the conformance suite, `lib/computerapi/computer/v1beta1/computertest/`, names those it covers.

**The contract is defined, and MICA serves it behind a switch.** A fake computer, `lib/computerapi/computer/v1beta1/computerfake/`, serves all of it for a client's tests. With the switch off a computer answers the node API alone ([workspace.md](./workspace.md)).

**The node agent has `describe`, the session, its processes and its six devices behind a switch that is off by default**, `nodeAPI.sessions` of its configuration, which it reads when it starts ([computer-sessions.md](../operations/computer-sessions.md)). They are `Sessions` in `host/internal/node/sessions.go`, below the node API's prefix of each Sandbox. They ask what the node API's calls ask, a decision server or Kubernetes RBAC, and take its credentials. Without them the node API answers those paths as it answers any path it does not know, and no halt reaches an `exec` or a `terminal`. Its tests run the suite's parts for the base calls, the session and the processes on both bindings, and those for the session and the processes again with the node API's own credentials and with each of the two that decide; the end-to-end tests run the last two against a real guest on each Driver. The parts for the devices run in both places too, against the node's own reader and fake drivers. What outlives the node agent, a halt of the computer and its processes, is in a file for each VM. It is removed with the VM, or kept beside the VM's suspend snapshot where there is one, and the VM that is restored from the snapshot takes it up. So a halt and the processes of a Sandbox outlive its suspend, and a Sandbox whose next VM boots anew, as where its snapshot does not match its Pod, begins with neither. While a VM sleeps the node agent asks nothing of its guest, and what the guest still says is not taken. A VM that is suspended runs on after its snapshot until its Pod's containers ended, for as long as the Pod's termination grace period at most, and its successor has only what the snapshot has: nothing new is begun there, and what a halt or a lease ends meanwhile is ended in both. A process needs release 26 of the runtime API, from which a restored Machine answers for the commands of its snapshot (RA-212). On one host without Kubernetes `mica-host` serves the same code on each client's own socket, where the sessions are always on ([one-host.md](../operations/one-host.md)), and the suite runs there too, but for what only a token or a policy has.

**A computer's sessions have a device while its VM has one on** ([device-driver.md](./device-driver.md)): `host/internal/node/session/` keeps who holds it, what it was asked to do and how each action ended, and tells the driver's host of `host/internal/devices/`. On the socket a client is offered the pictures in shared memory and in H.264, and over the network in H.264 alone. Sound that a client does not take is kept up to 512 KiB, and one `Speak` may have 1 MiB ahead of what was heard at most, whatever its driver offers. Of the trees a session was given in the last minute 1,024 are kept, fewer where a guest gives their nodes scattered numbers.

## Contents

- Scope and version
- Reaching a computer
- Describe
- Rights
- Sessions and leases
- Actions
- Two clients, and a person
- Halt
- Observations and frames
- Processes
- Sleep, wake and copy
- Rationale
- Open questions

## Scope and version

- The contract knows no client. A person's browser, a script and an agent's body use the same calls.
- **A role says one thing: whether a person is at the device now.** `person` is for a client that passes on what a person does as they do it; everything else, a script among them, is `agent`. The policy grants each.
- **[CC-1] Names carry the version.** The session is `session/v1beta1`, and `process` and each device has a version of its own, as `monitor/v1beta1`. A beta changes only in what breaks no caller; what would break one gets a new name, and the old one works beside it for one minor release (target.md §Compatibility and conformance).
- **[CC-2] Unknown fields.** A request or an action that carries a field the computer does not know, at any depth, is refused as `UNKNOWN_FIELD` and nothing of it is done. A client ignores an unknown field, capability or event in what it receives.
- `exec`, `terminal`, `files`, `ports` and `sleep` are base capabilities, at `v1`; `lib/computerapi/computerapi.go` holds every name. Their calls are node API v1's, unchanged, and this contract adds nothing to them but what §Halt says.

## Reaching a computer

A client needs a URL and a credential. The base calls, `describe` and the session are paths below that URL; in a cluster it is the node endpoint and the node API's prefix of the Sandbox.

| Path | Method | Answers |
|---|---|---|
| `describe/v1beta1` | GET | the `Description`, in the JSON form of protobuf |
| `session/v1beta1/control` | GET, an upgrade | the session's control connection |
| `session/v1beta1/media` | GET, an upgrade | its media connection |

- **[CC-3] Two bindings.** Over a network the upgrade is a WebSocket (RFC 6455) with the subprotocol `mica.session.v1beta1`, and each binary message is one protobuf message. On a Unix socket the same request carries `Upgrade: mica.session.v1beta1`, and after `101` each message is its length, four bytes with the highest first, then the protobuf message. Everything else is the same in both. A Unix socket serves HTTP/1.1 and, for the terminal, HTTP/2 without TLS.
- **[CC-4] Bounds.** A message on the control connection is at most 1 MiB, and one on the media connection at most 16 MiB, except its first, which is at most 4 KiB. A longer one, or one that is not a protobuf message, ends the connection.
- **[CC-42] Limits.** A computer bounds what clients can make it keep ([ADR 0237](./adr/0237-a-computer-counts-its-limits-by-caller-and-keeps-room-for-a-session-that-names-the-role-person-at-its-upgrade-amending-adr-0232-item-13.md)). It counts by caller, and a caller acting through an actor is another caller. Each may have at least this much:

| What | At least | Past it |
|---|---|---|
| Open sessions | 8 | the upgrade is refused with status 429 and the problem `limit` |
| Leases of a session | 16 | `LIMIT` |
| Requests of a session that wait for their answer | 32 | `LIMIT`; a `Halt` is always taken |
| Running processes that sessions started, for each role they were started in | 64 | `LIMIT` |
| Bytes of pools | four pools of its largest picture, for one reader each | `LIMIT`; a `SetReaders` refused so keeps the old pool |
| New pools its requests open in a minute, in all its sessions | 8 | `LIMIT`, the same |
| New pools in the room that is kept for a person, in a minute | 8, beside those | `LIMIT` |
| Keys of a session's actions that the computer still remembers | 16,384 | `BUSY` |
| Bytes of the key of an action or a process | 128 | `INVALID` |
| Bytes of the name of the container a process starts in | 63, the longest name Kubernetes gives one | `INVALID` |
| Bytes that wait to be sent on a control connection | 4 MiB | the connection ends, since its client does not read |

- **A pool that closed with its lease or by a `SetReaders` counts until its session ends**, since the client may still hold its memory. It does not matter how the lease ended: one that expired counts the same. One that the computer replaced by itself, as after a new size or a wake, does not. The memory of an ended session's pools cannot be counted, which is why new ones are bounded by the minute too.
- A computer may bound all callers together too, at no less than twice what one may have. Running processes are counted for each role apart in both bounds, by the role they were started in: what runs in the role agent, a person's own scripts too, takes no room from what a person starts. **Room is kept for a person** beyond both bounds: one more session of each caller, and one more pool of one reader for it, go only to a session that named the role `person` at its upgrade. So whatever agents hold within these limits, a person can open a session and halt the computer. They can see the screen too, unless clients on the same host keep the memory of so many closed pools that the devices went down ([device-driver.md](./device-driver.md)).
- **The room that is kept goes to the newest.** When a caller comes again naming `person` and either bound leaves no room, its session on the kept place ends as `REPLACED`, and the new one gets the place and the kept pool. The old one ends only once the new upgrade's origin, credential, `sandbox.describe` and role were all allowed. A person whose connection was lost need not wait until the old session ends by itself. A client that is told `REPLACED` asks its person before it opens a session again, since two that came back by themselves would end each other's without end.
- **A client may name its role at the upgrade**, as `session/v1beta1/control?role=person`. The policy is asked for the role then, a refusal is status 403, and it is the session's role (CC-46). A client that passes on what a person does names it there; one that does not can name it later and gets none of the room that is kept.
- The credential is given at the upgrade as to a base call: a bearer token, a client certificate, or on one host the socket itself, which MICA made for the computers and roles it opens. An error before the upgrade is a problem of RFC 9457, as the node API's are.
- **[CC-43] An upgrade with an `Origin` header is refused** with status 403 and the problem `origin`, unless the operator listed that origin; the list is empty by default. A browser sends the header by itself and cannot send a token or a proof, so a page reaches a computer through a program of its own server, which holds the credential. This contract has no other way to give one.
- **[CC-5] A token bound to a key** has the claim `cnf.jkt` and comes with a DPoP proof (RFC 9449), signed with ES256: the token by the scheme `DPoP` in the header `Authorization` and the proof in the header `DPoP`, at every call, the upgrade and `describe` among them, and `Renew.proof` at a renewal. The header's proof has the call's method as `htm`, its URL as `htu` and `ath` for the token. A renewal's has `htm` `GET`, the control connection's URL as `htu`, `ath` for the token, and the `nonce` last given. A bound token without its proof or by the scheme `Bearer` is refused, and so is a token with another member of `cnf`. **A proof is taken once**, by a renewal that is then refused too, and only from 5 seconds before its `iat` to a minute after it. The URL names a host that the computer is served as, and a program that serves it and starts anew refuses for some seconds the proofs that an earlier run of it may have taken ([ADR 0252](./adr/0252-the-node-api-takes-a-token-bound-to-a-key-only-with-a-dpop-proof-for-the-call-each-proof-once-amending-adr-0125-item-3-and-adr-0232-item-12.md), [ADR 0254](./adr/0254-a-dpop-proof-names-a-host-the-node-agent-is-served-as-and-after-a-start-none-is-taken-that-an-earlier-run-may-have-taken-amending-adr-0252-items-3-and-4.md)). A token with no `cnf` is accepted as today.
- **The control connection carries only small messages**; frames, sound and a process's input and output go on the media connection. The computer always reads the control connection and never waits in it for an action to end, so a halt is acted on when it arrives.
- **[CC-6] The media connection** opens with the session and the secret `Welcome` gave. A second one replaces the first. Losing it ends no lease and no process. On a new one every open pool is given again, all its slots count as given back, each watch begins with a whole frame or tree, and a read of output is asked for again.

## Describe

- **[CC-7]** Every computer answers `describe`: its identifier, its state, and its capabilities with their versions and what each offers. `session/v1beta1` is among them where there are sessions. It lists a device while its driver is turned on, also while the driver is being started again. It is the one call a computer must have.
- **[CC-8]** `describe` neither wakes a computer nor keeps it awake.

## Rights

The computer asks the policy when a right is taken, not at each action: the decision server by AuthZEN, or Kubernetes RBAC with verbs on subresources of `sandboxes` in `agents.x-k8s.io`, as [ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) has it for the node API.

| Asked at | AuthZEN action | Property | RBAC verb and subresource |
|---|---|---|---|
| `describe`, and opening a session | `sandbox.describe` | | `get` `describe` |
| `acquire`, and an upgrade that names a role, for the role | `sandbox.role.assume` on the resource type `sandbox-role` | | `create` `person` or `create` `agent` |
| `acquire` to watch a device | `sandbox.device.watch` | `device`, such as `monitor` | `get` and the device's name |
| `acquire` to control a device | `sandbox.device.control` | `device` | `update` and the device's name |
| `acquire` of `process` | `sandbox.process` | | `create` `process` |
| `halt` of the computer | `sandbox.halt` | | `create` `halt` |
| `resume` of the computer | `sandbox.resume` | | `delete` `halt` |

- **[CC-9] The role is a resource of its own.** Its id is `<namespace>/<name>/<role>`, and its properties are the Sandbox's and `role`. `acquire`, and `halt` and `resume` of the computer, ask for the role and for the action, and need both. So RBAC grants a role without seeing the actor, which it cannot read.
- **[CC-10] A lost right ends the lease within one renewal.** `Renew` asks both questions again for each lease, past any cached decision. A refused lease ends at once. When no decision can be had the renewal is refused as `POLICY_UNAVAILABLE`, the leases and the session keep the time they had, and the client may ask again. A refusal does not wait for the rest: what was refused ends at once also when another question got no decision.
- **[CC-44] A session is renewed too.** `Renew` asks for `sandbox.describe` again as well, and for the role if the upgrade named one, and needs no lease. A session that was not renewed for `Welcome.session_ttl`, 60 seconds, ends, and one that is refused either ends at once. The computer sends `SessionEnded` with the reason as the last message, where the connection still takes one, and closes both connections.
- **[CC-45] What an expired credential may still do.** Once the token or certificate last given has expired, the session's requests are refused as `CREDENTIAL_EXPIRED`, except `Renew`, `Cancel`, `ReleaseLease`, `ReleaseSlot` and a `Halt` of the session. A `Renew` with a valid token ends that. A certificate cannot be renewed, so once it has expired its session ends within the `session_ttl`. Until then each `Renew` verifies it again by what the computer trusts at that time.
- A renewal's token names the same caller and the same actor as the one before; another is refused.
- A socket made for a client on one host names its computers and roles, and stands for these answers where no policy is set.

## Sessions and leases

- **[CC-11] A session lives as long as its control connection.** When that ends, for whatever reason, its leases end at once.
- **[CC-46] A session has one role.** The upgrade or the first request that names a role and is taken sets it, and one that names the other is refused as `INVALID`. A client that needs both opens two sessions.
- **[CC-12] A lease lasts its `ttl`**, 1 to 60 seconds and 10 when the client names none, and a renewal extends all of the session's. A `ttl` outside that range is given as the nearest end of it, and `Acquired.ttl` says what was given. A lease that ends makes the device it controlled neutral: keys and buttons up, sound stopped. It does so only when its role has the device now: while a person has the devices the end of an agent's lease lets nothing go, and while none has them the end of a person's lease that was never used lets nothing of an agent's go. Neutral ends no watch: frames, trees and sound of the speaker go on. This does not need the client, and a driver does it alone when the host is silent ([device-driver.md](./device-driver.md)).
- An `Acquire` names one capability. Watching and controlling one device are two leases.
- **[CC-13]** Watching, renewing and an open session do not keep a computer awake; an action and a running process do.
- Every event carries its header: the stream, a sequence number that shows a gap, when it happened and arrived, the generation, what led to it, its source and who says so. The keys of another session's actions are never among the causes.
- **[CC-14] What the guest says is a claim.** `TRUST_GUEST` marks every observation, state of a device, progress and end that came from the guest, `OUTCOME_DONE` and what was applied among them: the user of a computer may be root in it, so a result is not proof that something happened. `TRUST_HOST` marks what the host knows by itself: a refusal, an expiry, a lost lease, a halt, an uncertain end.

| Class | Rule when the client is slow |
|---|---|
| `State`, `Holders`, `DeviceNeutral`, the state of a pointer or keyboard, a frame, a tree | only the latest is kept |
| `LeaseLost`, progress and ends, `ProcessEnded` | in order, never dropped; `max_pending` bounds them |
| sound, process output | in order, bounded, a gap shows in the position or offset |

## Actions

- **[CC-15] Accepted or refused, then one end.** An accepted action has zero or more progress events and exactly one end: done, failed, cancelled, expired or uncertain. A refused one did nothing. Actions of one device run in the order they were accepted.
- **[CC-16] A key is done once.** The same action under the same key is accepted with `repeated` and its end is sent again; another action under it is refused as `KEY_REUSED`. It is the same action when everything but its epoch and its expiry is equal, so a client may send it again with new ones. A key is remembered until 60 seconds after its action ended. This is looked at before the checks below.
- **[CC-17] An action expires.** `expires_ns` is required, at most 60 seconds ahead, on the computer's clock. An action that arrives after it is refused as `EXPIRED`, and one whose turn comes after it ends as expired.
- **[CC-18] An action that carries a position or names an element needs an observation** this session was given, a frame or a tree. Without one it is refused as `OBSERVATION_REQUIRED`, and with one of an earlier generation as `OBSERVATION_STALE`. Every frame and tree the session was given in the present generation holds, however old it is, so a client may think as long as it needs; only a tree older than 60 seconds when the action arrives is refused as `OBSERVATION_STALE` too. Press, release and typing need none.
- A position is in pixels of the frame the action names, which the computer converts to the monitor, or in pixels of the monitor when it names a tree.
- **[CC-19]** With `unchanged`, a pointer action is refused as `OBSERVATION_STALE` when that part of the frame, or of the monitor for a tree, has changed since, or when the computer no longer knows whether it has. A change counts from when the reading of a tree began, which is its `read_ns` before it came to the host, so one that the tree shows already may count too. A computer that cannot tell says so in `describe` and refuses the field as `UNSUPPORTED`.
- **[CC-20] Busy.** A device's queue holds `max_pending` actions of a lease; one more is refused as `BUSY`, so the client waits and no queue grows.
- **[CC-21] Uncertain.** When a device's program ends, or the computer sleeps, every accepted action of it that has not ended ends as uncertain, those that waited too. Neither the computer nor the client does it again; the client looks.
- **[CC-47] A device whose program ended** is started again. The generation goes up when it ended and again when it is back, for a person too, since the program may have been the screen itself, with every window in it. `DeviceNeutral` comes with `confirmed` false. Leases go on while they are renewed. In between, an `Act` on the device and an `Acquire` of it are refused as `DEVICE_DOWN`. Once it is back, each watch of it gets a new pool and a whole frame or tree.
- **[CC-22] Sound sent to a computer is one long action**, a `Speak`. Its samples may run ahead by `max_ahead`; a piece beyond that is refused as `BUSY`. Its progress and its end, a cancelled one too, say how much was heard.

## Two clients, and a person

- **[CC-23] The first holder of a role keeps the device.** A second client that asks to control it in the same role is refused as `HELD`, whoever it is, until the lease ends. `Holders` tells every session when that is, so nobody has to ask in a loop. A session that holds the device and asks again is refused the same way.
- A person and an agent can each hold control of one device at the same time.
- **[CC-24] A person wins at once.** The first action of a person takes every device of the computer that takes actions: the generation goes up, the devices are made neutral, agents' accepted actions are cancelled and their new ones refused as `HELD`. The agents keep their leases, and an agent may acquire one meanwhile; its actions are refused as `HELD`.
- **[CC-25]** The person has the devices until their last lease of control ends, or until they have done nothing for the time `still` named, when it named one. When their hold ends, by `still` too, the devices they had are made neutral first, so nothing they held down passes to an agent. Then the generation goes up again, so an agent looks before it acts.
- A person's own action is refused as stale only for an observation from before a resize, a wake or the end of a device's program, not for the generations their taking over raised.
- This holds for sessions. A program that already runs in the computer can inject input in it.

## Halt

- **[CC-26] A halt of the session** needs no right but the session. Its epoch goes up, its actions are cancelled, the devices are made neutral that it controls by a lease of its own and its role has now, and the groups of its processes sent SIGTERM, and SIGKILL after 5 seconds. Its processes are those it started, and those it reaches by a lease it has while the session that started them is over. A process that a session still open started is not its own: there the halt refuses only this session's input and signals, and the process goes on. A `Resume` leaves the epoch as the halt made it. What another session of the role holds down stays, and its actions go on. A `Halt` of either scope that arrived is carried out also when its session ends before the policy has answered; nobody is told then. A `Resume` of either scope waits for the halts its own session sent before it, and undoes only halts of its scope that arrived before it: where a later one was carried out while it waited, it is refused as `HALTED`, and that halt stands. Until its `Resume`, every action and start is refused as `HALTED`, and so are input and signals for a process. An action of a device that does not answer the stop within 1 second ends as uncertain and not as cancelled, since its program is then taken as ended (CC-21, CC-47). An action that carries an epoch from before is refused after it too, so nothing sent before the halt is done after it.
- **[CC-27] A halt of the computer** does this to every session of the role agent, ends agents' running `exec` and `terminal` calls, and refuses new ones. It ends every process that was started in the role agent, also one whose session is over, and no other: the computer keeps with each process the role it was started in. A process a person started goes on also while an agent's session is attached to it, and only that session's input and signals are refused as `HALTED`. In a computer that sleeps the agents' processes are ended when it wakes, before anything else is asked of the guest. A session whose epoch this raised is told by `EpochRaised`. A person's sessions and processes go on. So does a program that neither a session nor a base call started, or that left its process group, unless the computer is paused.
- **[CC-28] What a person halted, only a person resumes.** A resume in the role agent is then refused as `FORBIDDEN`, and an agent's later halt does not change who halted it. A computer an agent halted is resumed by either role.
- **[CC-29] Who a base call counts as.** `exec` and `terminal` state no role. While the computer is halted, and for a call that runs when it is, a caller with an actor is an agent; another is a person if the policy grants them that role, and an agent when it refuses or cannot be asked. Such a call is refused with status 409 and the problem `halted`.
- A halt survives sleep and a restart of MICA's programs, since it is about the computer and not about a connection.
- `Halted` says that nothing more is begun. `DeviceNeutral` follows for each device and says whether the device confirmed it.
- It is a stop by software and not a safety-rated emergency stop.

## Observations and frames

- **[CC-30] On a Unix socket a frame is in a pool of slots** the client maps: one descriptor for each pool, sealed so that nobody can resize it and the client cannot write it. A pool belongs to one lease.
- **[CC-31] The client states its readers.** `readers` is how many hold slots at once, up to `max_readers`, and the pool has at least two slots more: one being written and one waiting. A slot is not written again until the client gave it back. While no slot is free, frames are left out and counted, and the newest is sent when one is.
- **[CC-32] Removing a reader takes a new pool.** An old mapping would go on showing new frames, so `SetReaders` makes a new pool, sends `PoolClosed` for the old one and writes nothing to it again.
- Over a network a frame comes as bytes, in H.264, and `readers` has no effect.
- **[CC-48] The host makes the H.264**, from the frames it copied, so no client decodes what the guest wrote. This holds while the process that makes it is not broken into ([ADR 0236](./adr/0236-the-reader-of-a-guests-messages-is-not-trusted-and-ends-with-mica-node-and-micad-hands-it-descriptors-on-a-socket-of-their-own-for-a-ticket-amending-adr-0233-item-8.md)). A computer's screen is encoded once and every watch gets the same. Where frames were left out for a slow client, the next one it gets is whole. Since that one goes to every watch, the computer makes one for a slow client at most once a second, and the slow client waits for it. How long a client may fall behind before frames are left out is the computer's to say; the node agent has about half a second of them wait ([ADR 0255](./adr/0255-the-h264-of-a-computers-screen-is-written-by-an-encoder-of-micas-own-in-the-process-that-reads-the-guest-and-a-slow-client-goes-on-with-a-whole-picture.md)).
- **[CC-33]** The first frame of a watch, and the first after the generation went up, is whole. An encoder that is shared makes a whole frame then, for every watch.
- **[CC-34]** A frame or tree that shows the effect of a session's action names the action among its causes, where the driver knows it. Where the screen showed the effect before the action ended and changed no more, a frame of the same picture follows the end and names it.
- **A tree holds what the screen shows**, from every program that tells of its elements ([ADR 0257](./adr/0257-the-elements-of-a-screen-are-what-it-shows-read-over-at-spi-from-every-program-the-browser-too-and-a-tree-is-an-observation-for-the-pointer-as-well-as-for-its-nodes.md)). What is scrolled away, hidden, covered by another window, or in a program that does not answer is left out; a tree that misses such a program says that it is cut, and the program is asked again by itself ([ADR 0258](./adr/0258-a-tree-that-misses-a-program-says-that-it-is-cut-and-the-program-is-asked-again-after-a-wait-that-doubles-amending-adr-0257-items-4-and-5.md)). An element that only arranges others is left out too, and those in it take its place. The value of a password field is left empty.

## Processes

- **[CC-35] A start is done once.** The key is the caller's on this computer, across sessions, and the same start under it answers the process that is there: everything but its lease and its epoch is equal, and another is refused as `KEY_REUSED`. A caller sees only its own processes; a caller acting through an actor is another caller.
- **[CC-36] The start says what ends the process.** `END_OF_LIFE_LEASE` ends it with the lease, as a halt does. `END_OF_LIFE_ITSELF` lets it go on, and a later session of the caller attaches to it by id or key. A halt of the computer ends it when an agent started it. `ListProcesses` answers the caller's processes, for one that lost its keys.
- **[CC-37] Output has offsets.** A read begins at any offset that is kept and goes on to the end; one that is no longer kept is refused as `EXPIRED` with the earliest that is. A slow reader does not stop the process and sees a gap.
- **[CC-38] Input has offsets.** What was sent is not written twice, a piece that leaves a gap is refused as `INVALID`, and one that goes further than the window beyond what the command took as `BUSY`. The offset a status names is never less than what the command took. While the computer does not know that, as after a restart of the program that serves it, it refuses the start, the attach or the list that would name it as `BUSY`.
- **[CC-39]** A signal goes to the whole group.
- An ended process, its output and its key are kept at least 10 minutes, while the computer's memory is. A computer may drop the oldest of them sooner when more than 64 have ended.

## Sleep, wake and copy

- **[CC-40]** `Acquire` wakes a sleeping computer, as a base call does. An action on a sleeping computer is refused as `ASLEEP`, and so are the start of a process and a signal. Input for a process is taken and given to it after the wake. An `Acquire` that cannot wake the computer, as while its Sandbox is being suspended, is refused as `ASLEEP` too. Leases go on through sleep while they are renewed.
- **[CC-41]** A wake raises the generation, makes every device neutral and opens a new pool for each watch. Until a device's driver is connected again, an `Act` on it is refused as `DEVICE_DOWN`.
- A copy is a computer with an identifier of its own and has no session. It has an address, a hostname and a machine ID of its own, and random numbers and a clock that are not the snapshot's. Everything else is as it was in the snapshot: a program that ran goes on, with whatever it had read or drawn before, and so do the kernel's boot ID, the files and any login made in the computer.

## Rationale

- ADR 0232 and ADR 0237 hold the choices this version made and what each rejected; ADR 0213 and ADR 0215 hold the shape.
- The session names its devices in its messages, rather than carrying any message by name, because a computer checks every action and can check only a device it knows.
- The messages of a device are shared with the Driver contract, so that a device has one meaning on both sides of the host.

## Open questions

- [CC-13] and [CC-48] have no scenario: when a computer goes to sleep by itself is its owner's rule, which the suite cannot set, and where a picture was encoded does not show in it.
- `touch`, `camera`, `clipboard`, `snapshot`, `restore` and `copy` have names and no messages.
- A second monitor of one computer: the contract has one device of each kind.
