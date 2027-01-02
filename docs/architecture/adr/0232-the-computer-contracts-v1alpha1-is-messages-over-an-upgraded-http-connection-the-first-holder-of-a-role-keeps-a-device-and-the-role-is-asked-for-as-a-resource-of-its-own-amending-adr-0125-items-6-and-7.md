# ADR 0232: The Computer contract's v1alpha1 is messages over an upgraded HTTP connection, the first holder of a role keeps a device, and the role is asked for as a resource of its own, amending ADR 0125 items 6 and 7

> Status: accepted; item 12 amended by [ADR 0252](./0252-the-node-api-takes-a-token-bound-to-a-key-only-with-a-dpop-proof-for-the-call-each-proof-once-amending-adr-0125-item-3-and-adr-0232-item-12.md)
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) and [ADR 0215](./0215-the-session-has-a-unix-socket-binding-on-one-host-and-a-websocket-binding-over-a-network-and-webrtc-can-join-later-as-a-third-amending-adr-0118-items-13-and-18.md) give the shape of the Computer contract and leave to step 1 ([#1371](https://github.com/garamsh/mica/issues/1371)): the names of the policy's actions, who wins between two clients of one role, the two scopes of halt, what a result is worth, the readers of shared frames, the binding of a token to its key, and the exact fields.
- [#1372](https://github.com/garamsh/mica/issues/1372) and [#1373](https://github.com/garamsh/mica/issues/1373) are built side by side against the definition, so it has to be complete enough for both.
- The capability specification moves here from garam's repository later. The node API and the names of `sandbox.garam.sh` do not change now.
- The node API's `exec` and `terminal` state no role, and a halt of the computer has to end the agents' and leave a person's.

## Decision

The rules are in [computer.md](../computer.md); this records what was chosen.

1. **The contract is the module `lib/computerapi/`**, beside the other API modules, and it imports no other module of MICA, so that another repository can require it. The capability specification joins later as a sibling module.
2. **The computer's URL is the node API's prefix of the Sandbox**, and `describe` and the session are paths below it, each with its version. The base capabilities are node API v1's calls as they are.
3. **Both bindings are an HTTP upgrade followed by the same protobuf messages**: WebSocket over a network, and a protocol of our own name on the Unix socket, where a pool's descriptor can come with a message. A session has a control connection and a media connection in both.
4. **Stop is on the control connection, which the computer never stops reading.** Everything large is on the other one, and a full queue refuses an action instead of making the connection wait.
5. **The first client that holds a role on a device keeps it.** Another of the same role is refused and told by an event when the device is free.
6. **A person's first action takes every device that takes actions, not only the one it was made on**, and the generation goes up when the person takes over and when they leave.
7. **The policy's names are `sandbox.describe`, `sandbox.role.assume`, `sandbox.device.watch`, `sandbox.device.control`, `sandbox.process`, `sandbox.halt` and `sandbox.resume`.** The role is asked for on a resource of its own, `sandbox-role`, or as RBAC's `create` on the subresource `person` or `agent`. In RBAC each device is a subresource.
8. **A halt has the scope session or computer.** A session's needs no right beyond the session. A computer's needs the right and a role, lasts through sleep and restarts, reaches the processes agents started whose session is over, and one made by a person is ended only by a person.
9. **A base call counts as an agent's when its caller has an actor, or when the policy does not grant the caller the role person.** This is asked only while a computer is halted or being halted.
10. **A result is the guest's word.** Every event says whether the host or the guest says so, and an end marked done is the guest's.
11. **A client states at `acquire` how many readers hold frames.** The pool has at least two slots more, belongs to one lease, and is replaced whenever the number is set again.
12. **A bound token is one with `cnf.jkt`, proven by DPoP**, with a new nonce for each renewal. A session has to be renewed as its leases are, and an expired credential takes nothing new.
13. **A session ends with its control connection.** What has to outlive it is a process started to do so. It has one role, which says only whether a person is at the device, so a script is an agent.
14. **A device's messages are a package of their own**, shared with the Driver contract, and the session names each device it carries in a oneof.
15. **An observation holds for its whole generation**, and the end of a device's program begins a new one.
16. **H.264 is made on the host, once for a computer's screen**, in the confined process of [ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md) item 8.
17. **A browser goes through a program of its own server.** An upgrade with an `Origin` that is not on the operator's list is refused.
18. **What clients can make a computer keep is bounded**, with the least a computer allows stated.

## What this amends

- [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6: the Computer contract's actions are named in `lib/computerapi/` and [computer.md](../computer.md), beside the node API's in `lib/nodeapi/` and workspace.md, and one of them is asked on a resource that is not the Sandbox.
- ADR 0125 item 7: the verbs and subresources of item 7 here join its table. The ClusterRole `mica-node-api` is not changed until a program serves the contract.

## Consequences

- The base part of the conformance suite is node API v1's calls, which the present node API can pass with no change; `describe` and the session are parts it does not have yet.
- A caller that repeats an action after its session was lost cannot find it by its key. It looks at the computer again, as after an uncertain end.
- A client that lost its network waits up to its own lease's time before it can control the device again, if the computer did not see the connection end.
- While a decision server is away, a halted computer refuses a person's `exec` too.
- A new device or a new version of one is a new field in the session's messages.
- A viewer on a network costs the host CPU for one encoder of the screen, however many watch, and a whole frame made for one is sent to all.
- An operator who grants the control of a computer grants a role and each device.

## Signs the decision was wrong

- People are refused their own device after a lost connection often enough that they ask for a way to take it back.
- A halt waits behind other messages of the control connection on a network that people use.
- Clients want to hand one watch to readers they do not trust, for which one pool for each lease is not enough.
- Operators grant `person` to programs because the two questions at `acquire` are too much to set up.

## Options considered

- **H.264 made in the guest.** It would cost the host nothing, and every client would then decode what a hostile guest wrote.
- **An encoder for each watch.** Each could have its own rate, at the host's cost for each viewer.
- **A session's last 128 observations.** At 60 frames a second that is about 2 seconds, less than a program that thinks needs.
- **A way to give a browser's credential**, such as a token in the subprotocol. It would put a token where servers log it and a page's scripts can read it.
- **A new top folder `specs/`** for the contract. It would hold what units import, which `lib/` already does under rules that `make lint-imports` checks.
- **gRPC.** It carries no descriptor, and a browser does not speak it without a proxy.
- **A raw protocol on the Unix socket, with no HTTP.** The base calls and the credential would then need a second way in.
- **A third connection for stop.** The target counts two, and the control connection holds nothing a stop would wait for. A driver does get a stop connection, since its actions wait in line there ([ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md)).
- **The last client wins**, as with a remote desktop. Two agents would take the device from each other without end.
- **A queue of waiting clients.** A client that went away would be given the device; the event serves the same need.
- **A person takes only the device they touch.** An agent would go on typing into the window the person just clicked.
- **One policy action with the role as a property.** RBAC cannot read a property, so any holder could call itself a person.
- **One RBAC subresource for all devices.** Whoever may see the screen could then hear the microphone's program or type.
- **Every base call refused during a halt.** The person who halted could not look into the computer.
- **A descriptor for each slot.** More to pass and close, and removing a reader needs new memory all the same.
- **A token bound to a client certificate** (`cnf.x5t#S256`). The node API refuses a certificate and a token together.
- **Any message by name in the session** (`google.protobuf.Any`). A computer has to check each action, and can check only a device it knows.
- **A session that survives its connection for a while.** Queued actions would be done after the client was gone, which the design forbids.
