# The Computer contract

What a client may ask of a computer, whoever the client is: the description, the session and its bindings, the rights, and the rules of version `v1alpha1` ([ADR 0232](./adr/0232-the-computer-contracts-v1alpha1-is-messages-over-an-upgraded-http-connection-the-first-holder-of-a-role-keeps-a-device-and-the-role-is-asked-for-as-a-resource-of-its-own-amending-adr-0125-items-6-and-7.md), after [ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) and [ADR 0215](./adr/0215-the-session-has-a-unix-socket-binding-on-one-host-and-a-websocket-binding-over-a-network-and-webrtc-can-join-later-as-a-third-amending-adr-0118-items-13-and-18.md)). The encoding is `lib/computerapi/proto/mica/`; the comments there say what each field holds, and this file says what a computer must do. A `[CC-<n>]` tag names a requirement, and each scenario of the conformance suite, `lib/computerapi/computer/v1alpha1/computertest/`, names those it covers.

**The contract is defined and no program of MICA serves it yet.** A fake computer, `lib/computerapi/computer/v1alpha1/computerfake/`, serves all of it for a client's tests. The session is built by [#1373](https://github.com/garamsh/mica/issues/1373), the devices by [#1372](https://github.com/garamsh/mica/issues/1372) and [#1374](https://github.com/garamsh/mica/issues/1374). What a computer answers today is the node API ([workspace.md](./workspace.md)), whose tests run the suite's base part.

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

- The contract knows no client. A person's browser, a script and an agent's body use the same calls, and `person` and `agent` are roles a policy grants.
- **[CC-1] Names carry the version.** The session is `session/v1alpha1`, and `process` and each device has a version of its own, as `monitor/v1alpha1`. An alpha may change in any release; both sides pin the exact release (target.md §Compatibility and conformance).
- **[CC-2] Unknown fields.** A request or an action that carries a field the computer does not know, at any depth, is refused as `UNKNOWN_FIELD` and nothing of it is done. A client ignores an unknown field, capability or event in what it receives.
- `exec`, `terminal`, `files`, `ports` and `sleep` are base capabilities. Their calls are node API v1's, unchanged, and this contract adds nothing to them but what §Halt says.

## Reaching a computer

A client needs a URL and a credential. The base calls, `describe` and the session are paths below that URL; in a cluster it is the node endpoint and the node API's prefix of the Sandbox.

| Path | Method | Answers |
|---|---|---|
| `describe` | GET | the `Description`, in the JSON form of protobuf |
| `session/v1alpha1/control` | GET, an upgrade | the session's control connection |
| `session/v1alpha1/media` | GET, an upgrade | its media connection |

- **[CC-3] Two bindings.** Over a network the upgrade is a WebSocket (RFC 6455) with the subprotocol `mica.session.v1alpha1`, and each binary message is one protobuf message. On a Unix socket the same request carries `Upgrade: mica.session.v1alpha1`, and after `101` each message is its length, four bytes with the highest first, then the protobuf message. Everything else is the same in both. A Unix socket serves HTTP/1.1 and, for the terminal, HTTP/2 without TLS.
- **[CC-4] Bounds.** A message on the control connection is at most 1 MiB, and one on the media connection at most 16 MiB. A longer one, or one that is not a protobuf message, ends the connection.
- The credential is given at the upgrade as to a base call: a bearer token, a client certificate, or on one host the socket itself, which MICA made for the computers and roles it opens. An error before the upgrade is a problem of RFC 9457, as the node API's are.
- **[CC-5] A token bound to a key** has the claim `cnf.jkt` and comes with a DPoP proof (RFC 9449): the header `DPoP` at the upgrade and at `describe`, and `Renew.proof` at a renewal. A renewal's proof has `htm` `GET`, the control connection's URL as `htu`, `ath` for the token, and the `nonce` last given. A bound token without its proof is refused, and so is a token with another member of `cnf`. A token with no `cnf` is accepted as today.
- **The control connection carries only small messages**; frames, sound and a process's input and output go on the media connection. The computer always reads the control connection and never waits in it for an action to end, so a halt is acted on when it arrives.
- **[CC-6] The media connection** opens with the session and the secret `Welcome` gave. A second one replaces the first. Losing it ends no lease and no process.

## Describe

- **[CC-7]** Every computer answers `describe`: its identifier, its state, and its capabilities with their versions and what each offers. It lists a device only while its driver is on. It is the one call a computer must have.
- **[CC-8]** `describe` neither wakes a computer nor keeps it awake.

## Rights

The computer asks the policy when a right is taken, not at each action: the decision server by AuthZEN, or Kubernetes RBAC with verbs on subresources of `sandboxes` in `agents.x-k8s.io`, as [ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) has it for the node API.

| Asked at | AuthZEN action | Property | RBAC verb and subresource |
|---|---|---|---|
| `describe`, and opening a session | `sandbox.describe` | | `get` `describe` |
| `acquire`, for the role | `sandbox.role.assume` on the resource type `sandbox-role` | | `create` `person` or `create` `agent` |
| `acquire` to watch a device | `sandbox.device.watch` | `device`, such as `monitor` | `get` and the device's name |
| `acquire` to control a device | `sandbox.device.control` | `device` | `update` and the device's name |
| `acquire` of `process` | `sandbox.process` | | `create` `process` |
| `halt` of the computer | `sandbox.halt` | | `create` `halt` |
| `resume` of the computer | `sandbox.resume` | | `delete` `halt` |

- **[CC-9] The role is a resource of its own.** Its id is `<namespace>/<name>/<role>`, and its properties are the Sandbox's and `role`. `acquire`, and `halt` and `resume` of the computer, ask for the role and for the action, and need both. So RBAC grants a role without seeing the actor, which it cannot read.
- **[CC-10] A lost right ends the lease within one renewal.** `Renew` asks both questions again for each lease, past any cached decision. A refused lease ends at once. When no decision can be had the renewal is refused as `POLICY_UNAVAILABLE`, the leases keep the time they had, and the client may ask again.
- A renewal's token names the same caller and the same actor as the one before; another is refused.
- A socket made for a client on one host names its computers and roles, and stands for these answers where no policy is set.

## Sessions and leases

- **[CC-11] A session lives as long as its control connection.** When that ends, for whatever reason, its leases end at once.
- **[CC-12] A lease lasts its `ttl`**, 1 to 60 seconds and 10 when the client names none, and a renewal extends all of the session's. A lease that ends makes the device it controlled neutral: keys and buttons up, sound stopped. This does not need the client, and a driver does it alone when the host is silent ([device-driver.md](./device-driver.md)).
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
- **[CC-16] A key is done once.** The same action under the same key is accepted with `repeated` and its end is sent again; another action under it is refused as `KEY_REUSED`. A key is remembered until 60 seconds after its action ended. This is looked at before the checks below.
- **[CC-17] An action expires.** `expires_ns` is required, at most 60 seconds ahead, on the computer's clock. An action that arrives after it is refused as `EXPIRED`, and one whose turn comes after it ends as expired.
- **[CC-18] An action that carries a position or names an element needs an observation** this session was given, a frame or a tree. Without one it is refused as `OBSERVATION_REQUIRED`, and with one of an earlier generation as `OBSERVATION_STALE`. A session's last 128 observations are remembered. Press, release and typing need none.
- A position is in pixels of the frame the action names. The computer converts it to the monitor.
- **[CC-19]** With `unchanged`, a pointer action is refused when that part of the frame has changed since; a computer that cannot tell says so in `describe` and refuses the field as `UNSUPPORTED`.
- **[CC-20] Busy.** A device's queue holds `max_pending` actions of a lease; one more is refused as `BUSY`, so the client waits and no queue grows.
- **[CC-21] Uncertain.** When a device's program ends, or the computer sleeps, with an action under way, the action ends as uncertain. Neither the computer nor the client does it again; the client looks.
- **[CC-22] Sound sent to a computer is one long action**, a `Speak`. Its samples may run ahead by `max_ahead`; a piece beyond that is refused as `BUSY`. Its progress and its end, a cancelled one too, say how much was heard.

## Two clients, and a person

- **[CC-23] The first holder of a role keeps the device.** A second client that asks to control it in the same role is refused as `HELD`, whoever it is, until the lease ends. `Holders` tells every session when that is, so nobody has to ask in a loop.
- A person and an agent can each hold control of one device at the same time.
- **[CC-24] A person wins at once.** The first action of a person takes every device of the computer that takes actions: the generation goes up, the devices are made neutral, agents' accepted actions are cancelled and their new ones refused as `HELD`. The agents keep their leases.
- **[CC-25]** The person has the devices until their last lease of control ends, or until they have done nothing for the time `still` named, when it named one. Then the generation goes up again, so an agent looks before it acts.
- A person's own action is refused as stale only for an observation from before a resize or a wake, not for the generations their taking over raised.
- This holds for sessions. A program that already runs in the computer can inject input in it.

## Halt

- **[CC-26] A halt of the session** needs no right but the session. Its epoch goes up, its actions are cancelled, its devices made neutral and the groups of its processes sent SIGTERM, and SIGKILL after 5 seconds. Until its `Resume`, every action and start is refused as `HALTED`. An action that carries an epoch from before is refused after it too, so nothing sent before the halt is done after it.
- **[CC-27] A halt of the computer** does this to every session's agent leases, ends agents' running `exec` and `terminal` calls, and refuses new ones. A session whose epoch this raised is told by `EpochRaised`. A person's leases go on. A program that runs on its own in the guest goes on unless the computer is paused.
- **[CC-28] What a person halted, only a person resumes.** A resume in the role agent is then refused as `FORBIDDEN`. A computer an agent halted is resumed by either role.
- **[CC-29] Who a base call counts as.** `exec` and `terminal` state no role. While the computer is halted, and for a call that runs when it is, a caller with an actor is an agent; another is a person if the policy grants them that role, and an agent when it refuses or cannot be asked. Such a call is refused with status 409 and the problem `halted`.
- A halt survives sleep and a restart of MICA's programs, since it is about the computer and not about a connection.
- `Halted` says that nothing more is begun. `DeviceNeutral` follows for each device and says whether the device confirmed it.
- It is a stop by software and not a safety-rated emergency stop.

## Observations and frames

- **[CC-30] On a Unix socket a frame is in a pool of slots** the client maps: one descriptor for each pool, sealed so that nobody can resize it and the client cannot write it. A pool belongs to one lease.
- **[CC-31] The client states its readers.** `readers` is how many hold slots at once, up to `max_readers`, and the pool has at least two slots more: one being written and one waiting. A slot is not written again until the client gave it back. While no slot is free, frames are left out and counted, and the newest is sent when one is.
- **[CC-32] Removing a reader takes a new pool.** An old mapping would go on showing new frames, so `SetReaders` makes a new pool, sends `PoolClosed` for the old one and writes nothing to it again.
- Over a network a frame comes as bytes, in H.264, and `readers` has no effect.
- **[CC-33]** The first frame of a watch, and the first after the generation went up, is whole.
- **[CC-34]** A frame or tree that shows the effect of a session's action names the action among its causes, where the driver knows it.

## Processes

- **[CC-35] A start is done once.** The key is the caller's on this computer, across sessions, and the same start under it answers the process that is there. A caller sees only its own processes; a caller acting through an actor is another caller.
- **[CC-36] The start says what ends the process.** `END_OF_LIFE_LEASE` ends it with the lease, as a halt does. `END_OF_LIFE_ITSELF` lets it go on, and a later session of the caller attaches to it by id or key.
- **[CC-37] Output has offsets.** A read begins at any offset that is kept and goes on to the end; one that is no longer kept is refused as `EXPIRED` with the earliest that is. A slow reader does not stop the process and sees a gap.
- **[CC-38] Input has offsets.** What was sent is not written twice, a piece that leaves a gap is refused as `INVALID`, and one that goes further than the window beyond what the command took as `BUSY`.
- **[CC-39]** A signal goes to the whole group.
- An ended process, its output and its key are kept at least 10 minutes, while the computer's memory is.

## Sleep, wake and copy

- **[CC-40]** `Acquire` wakes a sleeping computer, as a base call does. An action on a sleeping computer is refused as `ASLEEP`. Leases go on through sleep while they are renewed.
- **[CC-41]** A wake raises the generation, makes every device neutral and opens a new pool for each watch.
- A copy is a computer with an identifier of its own and has no session.

## Rationale

- ADR 0232 holds the choices this version made and what each rejected; ADR 0213 and ADR 0215 hold the shape.
- The session names its devices in its messages, rather than carrying any message by name, because a computer checks every action and can check only a device it knows.
- The messages of a device are shared with the Driver contract, so that a device has one meaning on both sides of the host.

## Open questions

- [CC-13] has no scenario: when a computer goes to sleep by itself is its owner's rule, which the suite cannot set.
- How a tree of elements and a frame are joined under one observation: with the `elements` driver ([#1375](https://github.com/garamsh/mica/issues/1375)).
- Where H.264 is encoded ([#1373](https://github.com/garamsh/mica/issues/1373)).
- `touch`, `camera`, `clipboard`, `snapshot`, `restore` and `copy` have names and no messages.
- A second monitor of one computer: the contract has one device of each kind.
