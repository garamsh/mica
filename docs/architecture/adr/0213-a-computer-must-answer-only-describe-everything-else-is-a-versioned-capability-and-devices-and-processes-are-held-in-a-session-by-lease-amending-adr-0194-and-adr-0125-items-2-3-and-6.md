# ADR 0213: A computer must answer only `describe`, everything else is a versioned capability, and devices and processes are held in a session by lease, amending ADR 0194 and ADR 0125 items 2, 3 and 6

> Status: accepted; "v1.0.0" in it means MICA v0.4.0 ([ADR 0224](0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md)); item 4's name `session/v1` is amended by it
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- MICA is to give a computer whose devices a user turns on, to people, programs and agents. Its public contract today is the capability specification, garam's `specs/sandbox-capabilities`, which MICA implements ([ADR 0194](./0194-mica-implements-sandbox-capabilities-v1.md)). Nothing of this decision is built; [v1.md](../target.md) states the whole target.
- MICA's computers differ: devices are turned on per computer, and capabilities get new versions. A client has to ask what a computer offers rather than assume it.
- [Adam](https://github.com/garamsh/adam/blob/dev/docs/architecture/README.md) has kinds of device of its own, for whatever stands behind them: a MICA computer, a PC sandbox, a phone, a robot. If one project owned both sets of messages, MICA would follow an AI project's releases, or Adam would treat a phone and a robot as odd MICA computers.
- Capabilities are announced on a `RuntimeClass` today (ADR 0194 item 6), which a host without Kubernetes does not have.
- Node API v1's `exec` has no id, no cancel, no input and no way to attach again, and `micad` kills the command when the caller disconnects. A brain that works by commands needs all of these.
- A stream is authorized once, at its start ([ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6), so a session that lasts for hours would outlive the right that opened it.

## Decision

1. **The Computer contract is MICA's own, for any client.** Adam's kinds of device are not in it. Adam joins MICA by a connection plugin that translates, and no other machine has to implement this contract.
2. **The only thing every computer must answer is `describe`**: who it is, its capabilities with versions, sizes, formats and state. A client needs a URL and a credential. A `Sandbox` annotation and a `RuntimeClass` are how Kubernetes hands those out, not part of the contract.
3. **Everything else is a versioned capability**, the base ones included: `exec`, `terminal`, `files`, `ports` and `sleep`, as in node API v1. MICA has them.
4. **Devices and processes are held in a session, `session/v1`.** A client acquires them for watching or for control and gets a lease; observations, actions, results and stop flow in it. `acquire` states a role, person or agent, that the policy has to grant.
5. **`process` is a capability in the session**: start with a key, write input, read output from a cursor, signal the group, attach again after a lost connection, and say at the start whether it ends with the lease. `exec` stays as the short form.
6. **Devices each have their own capability and version**: `monitor`, `pointer`, `keyboard`, `touch`, `speaker`, `microphone`, `camera`, `clipboard`, `elements`. v1.0.0 builds `monitor`, `pointer`, `keyboard`, `speaker`, `microphone` and `elements`; the other names are kept. `snapshot`, `restore` and `copy` are capabilities of a computer's states.
7. **A lease is renewed with the credential the client has**: a token, a certificate or the scoped socket of item 12. At each renewal the computer checks the binding where the token has one and asks the policy again, so a lost right ends the lease within one renewal. This is for the session. An open `exec` or terminal stream of node API v1 stays authorized once and outlives a lost right; `process` under a lease is the form that does not.
8. **A watch does not keep a computer awake.** The capability says so, since node API v1 counts every call as use. A device action on a sleeping computer is refused as `asleep`.
9. **The capability specification moves from garamsh/garam to this repository after garam 0.1.0, history kept, and keeps the name `sandbox.garam.sh`.**
10. **MICA hands its frame slots as sealed, read-only descriptors** on its Unix socket, and takes a slot back when the client releases it. The list of picture formats is part of `monitor`.
11. **The contract has one server by nature, MICA: an exception to the rule of two production implementations** in [interfaces.md](../../convention/interfaces.md), whose words are "The first stable version (v1 under semver) needs two production implementations that pass the conformance test." In their place it has a fake that passes the suite, a black-box suite that reaches into no internals, and three independent callers: the `mica` command, garam's screen page and Adam's connection.
12. **On one host, a shared peer identity does not open every computer.** MICA gives a client a credential, or a socket of its own, that opens only the computers named and only the roles named. Adam's connection gets the role agent only.
13. **Halt has two scopes.** A client halts its own session: its devices go neutral and its processes are signalled. A person, or whoever holds the right, halts the computer: every agent session is halted, agents' `exec`, `terminal` and `process` are ended, and new ones are refused. Programs that already run on their own in the guest go on unless the computer is paused. What a person halted, only a person resumes.
14. **Each device says which actions need an observation**, and such an action is refused without one. An unknown field is refused in an action and in a request, and ignored in an observation and in an answer. The present v1 capabilities keep today's rules. Of control events only the latest for each device or lease is kept.
15. **A login is not taken out of the computer it was made in.** That computer's own sleep and local snapshots hold it. `copy` and an exported snapshot are refused for a computer of the kind engine inside. MICA cannot see a login made in another computer, so a copy carries whatever is in it, and the documents say so. A copy is a new computer with an identity of its own.

## What this amends

- [interfaces.md](../../convention/interfaces.md), for this contract only: item 11.
- garam ADR 0366 decision A item 4, "The browser, android and ios capabilities go into sandbox-capabilities v1": the contract is MICA's own, and another machine keeps its own protocol behind a connection plugin. It is garam's to amend.
- [ADR 0194](./0194-mica-implements-sandbox-capabilities-v1.md) item 1 and its erratum of 2026-12-21: the specification no longer lives in garam's repository once it has moved. This repository is its main user and implementer. Until the move, ADR 0194 stands as written.
- ADR 0194 item 6: a `RuntimeClass` annotation stays how Kubernetes announces capabilities, and `describe` is what the contract requires.
- [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 2: on one host, the scoped socket of item 12 is a credential too.
- ADR 0125 item 3: a session checks a token's binding to its key at each renewal.
- ADR 0125 item 6: a session is authorized again at each renewal.

## Consequences

- A client asks `describe` before it uses anything, base capabilities included.
- The node API checks no token binding today; step 1 of the order defines it and step 3 builds it.
- With no policy server, the role is asked for as a resource of its own at `acquire`, so RBAC can grant it without looking at the actor, which the built-in rule does not read ([ADR 0204](./0204-the-node-api-passes-the-callers-actor-to-the-decision-server-in-context-actor-and-caches-a-decision-per-actor-amending-adr-0125-items-6-and-8.md) item 3). The exact names are settled in step 1.
- Adam's messages and MICA's are defined twice, and a translation stands between them.

## Signs the decision was wrong

- Clients skip `describe` and assume the base capabilities, and break on computers that lack one.
- Clients other than Adam cannot use the contract without knowing how MICA is built, since no second server showed it.

## Options considered

- **A base that every computer has** (`exec`, `terminal`, `files`, `ports`, `sleep` as required calls). It is shorter for a client, and relaxing it later would break clients.
- **MICA's contract as Adam's, implemented by the PC sandbox, phones and others.** Phones and robots would have to look like MICA.
- **One set of device messages for both projects.** MICA would follow an AI project's releases.
- **Discovery by `RuntimeClass` only.** A computer on a host without Kubernetes then has no way to say what it can do.
- **Commands only as `exec`.** A lost connection leaves a long command dead or running with nobody able to stop it.
- **Authorize a session once.** A lost right would not end it.
- **The local socket's peer identity alone on one host.** Every client of one user would reach every computer of that user.
- **Leave the specification in garam's repository.** MICA is its main user and implementer, and the devices it adds are MICA's work.
