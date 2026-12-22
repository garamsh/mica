# ADR 0213: A computer must answer only `describe`, everything else is a versioned capability, and devices and processes are held in a session by lease, amending ADR 0194 and ADR 0125 item 6

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- MICA is to give a computer whose devices a user turns on, to people, programs and agents. Its public contract today is the capability specification, garam's `specs/sandbox-capabilities`, which MICA implements ([ADR 0194](./0194-mica-implements-sandbox-capabilities-v1.md)). Nothing of this decision is built; [v1.md](../v1.md) states the whole target.
- A phone, another vendor's sandbox or a person's own PC is a computer too. A phone has no `exec`, a person's PC should not be paused, and a cloud sandbox may lack files or ports. A client that relies on a base that is always there breaks when the base is later relaxed.
- Capabilities are announced on a `RuntimeClass` today (ADR 0194 item 6), which a computer outside Kubernetes does not have.
- Node API v1's `exec` has no id, no cancel, no input and no way to attach again, and `micad` kills the command when the caller disconnects. A brain that works by commands needs all of these.
- A stream is authorized once, at its start ([ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6), so a session that lasts for hours would outlive the right that opened it.

## Decision

1. **The only thing every computer must answer is `describe`**: who it is, its capabilities with versions, sizes, formats and state. A client needs a URL and a credential. A `Sandbox` annotation and a `RuntimeClass` are how Kubernetes hands those out, not part of the contract.
2. **Everything else is a versioned capability**, the base ones included: `exec`, `terminal`, `files`, `ports` and `sleep`, as in node API v1. MICA and the PC sandbox always have them; another computer need not.
3. **Devices and processes are held in a session, `session/v1`.** A client acquires them for watching or for control and gets a lease; observations, actions, results and stop flow in it. `acquire` states a role, person or agent, that the policy has to grant.
4. **`process` is a capability in the session**: start with a key, write input, read output from a cursor, signal the group, attach again after a lost connection, and say at the start whether it ends with the lease. `exec` stays as the short form.
5. **Devices each have their own capability and version**: `monitor`, `pointer`, `keyboard`, `touch`, `speaker`, `microphone`, `camera`, `clipboard`, `elements`. v1.0.0 builds `monitor`, `pointer`, `keyboard`, `speaker`, `microphone` and `elements`; the other names are kept. `snapshot`, `restore` and `copy` are capabilities of a computer's states.
6. **A lease is renewed with a fresh token.** At each renewal the computer checks the token's binding to its key and asks the policy again, so a lost right ends the lease within one renewal. This is for the session; an `exec` or terminal stream of node API v1 stays authorized once.
7. **A watch does not keep a computer awake.** The capability says so, since node API v1 counts every call as use. A device action on a sleeping computer is refused as `asleep`.
8. **The capability specification moves from garamsh/garam to this repository after garam 0.1.0, history kept, and keeps the name `sandbox.garam.sh`.**

## What this amends

- [ADR 0194](./0194-mica-implements-sandbox-capabilities-v1.md) item 1 and its erratum of 2026-12-21: the specification no longer lives in garam's repository once it has moved. This repository is its main user and implementer. Until the move, ADR 0194 stands as written.
- ADR 0194 item 6: a `RuntimeClass` annotation stays how Kubernetes announces capabilities, and `describe` is what the contract requires.
- [ADR 0125](./0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 6: a session is authorized again at each renewal.

## Consequences

- A client asks `describe` before it uses anything, base capabilities included.
- The node API checks no token binding today; step 1 of the order defines it and step 3 builds it.
- How the built-in RBAC rule, which does not read the actor ([ADR 0204](./0204-the-node-api-passes-the-callers-actor-to-the-decision-server-in-context-actor-and-caches-a-decision-per-actor-amending-adr-0125-items-6-and-8.md) item 3), grants the role person or agent is not decided.

## Signs the decision was wrong

- Clients skip `describe` and assume the base capabilities, and break on computers that lack one.
- A second implementation of the contract cannot serve `session/v1` without being built like `micad`.

## Options considered

- **A base that every computer has** (`exec`, `terminal`, `files`, `ports`, `sleep` as required calls). It is shorter for a client, and breaks at the first computer that cannot give one of them.
- **Discovery by `RuntimeClass` only.** A computer outside Kubernetes then has no way to say what it can do.
- **Commands only as `exec`.** A lost connection leaves a long command dead or running with nobody able to stop it.
- **Authorize a session once.** A lost right would not end it.
- **Leave the specification in garam's repository.** MICA is its main user and implementer, and the devices it adds are MICA's work.
