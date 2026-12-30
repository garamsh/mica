# Sessions with a workspace's computer

How to let programs open sessions with a Sandbox over the node API, and which rights to grant them. In a session a client runs processes that can outlive its connection, and a person can halt all that agents do in the Sandbox. What a session is and every rule of it is in [computer.md](../architecture/computer.md). Sessions are off by default.

## What it needs

- **The node API**, `node.nodeAPI.tlsSecretName` set ([cluster-install.md](./cluster-install.md) §The Secrets the operator makes first).
- **Release 26 of the runtime API** in each handler's `micad`, for the processes. The chart's node image holds `mica-node` and `micad` of the same release, so an upgrade of the chart brings both ([cluster-upgrade.md](./cluster-upgrade.md)).
- **Rights for the callers**, which nobody has at first (§The rights).

## Turning it on

```yaml
node:
  nodeAPI:
    sessions:
      enabled: true
      origins: []
```

The section is written as it is into the `nodeAPI` section of `mica-node`'s configuration file, and `mica-node` reads it when it starts. A change of these values replaces the node agent's Pods, and the VMs run on meanwhile. Where you write the file yourself, restart `mica-node`: until then it logs that `nodeAPI.sessions` changed and serves as before.

Each Sandbox then answers below `/v1/namespaces/<namespace>/sandboxes/<name>/`:

| Path | What it is |
|---|---|
| `describe/v1alpha1` | what the computer is and can do |
| `session/v1alpha1/control`, `session/v1alpha1/media` | a session's two connections, WebSockets |

Without sessions these paths answer as any path the node API does not have, with status 400.

**`origins` is for a page that opens a session from a browser**, and is empty by default: an upgrade that carries an `Origin` header is refused unless the list has that origin, written as the browser sends it, such as `https://screen.example.com`, with no path, no port where it is the scheme's own, and a name with other letters in its `xn--` form. A page cannot send a token, so it normally reaches a computer through a program of its own server, and that program needs no entry here.

## The rights

The policy is asked when a session opens, for each right it takes, and again at each renewal, which is at most a minute apart. A right you take away ends what was held by it at the next renewal.

A session acts in one of two roles. `agent` is for a program that acts by itself. `person` is for what a person does, comes before the agents, and is the role that can take back a halt a person made. **Grant `person` only to a program that opens a session in it for a person who is there**, never to an agent.

### With Kubernetes RBAC

Where no decision server is set, each question is a SubjectAccessReview on a subresource of `sandboxes` in `agents.x-k8s.io`. The chart makes a ClusterRole for each role and binds neither:

| ClusterRole | Grants |
|---|---|
| `sandbox-sessions-agent` | `get` `describe`; `create` `agent`; `create` `process`; `create` and `delete` `halt` |
| `sandbox-sessions-person` | `get` `describe`; `create` `person`; `create` `process`; `create` and `delete` `halt` |

Bind one in each namespace whose Sandboxes the program reaches:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: runner-sessions, namespace: team-a}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: sandbox-sessions-agent}
subjects: [{kind: ServiceAccount, name: runner, namespace: team-a}]
```

- `sandbox-node-api`, the ClusterRole of the node API's other calls, grants none of this, and these two grant none of its calls.
- **A role of your own that grants `sandboxes/*` or `*` in `agents.x-k8s.io` grants all of these as well**, `person` among them. Look for such roles before you turn sessions on.
- **A person's program that calls `exec` or `terminal` needs `create` `person` too**, or a halt of the computer holds its calls as an agent's.
- **RBAC does not see on whose behalf a token acts.** A token with an actor (`act`) is judged by its subject alone, so a program that acts for a person by such a token has what the person has, the role `person` too. Use a decision server where the two must be told apart.

### With a decision server

The server of `node.nodeAPI.authorization.authzen` is asked with these actions:

| Action | Resource | When |
|---|---|---|
| `sandbox.describe` | `sandbox`, `<namespace>/<name>` | `describe`, opening a session, each renewal |
| `sandbox.role.assume` | `sandbox-role`, `<namespace>/<name>/<role>`, with the property `role` | each right taken in a role, a connection that names one, and an `exec` or `terminal` while the computer is halted, for `person` |
| `sandbox.process` | `sandbox` | starting a process or attaching to one |
| `sandbox.halt`, `sandbox.resume` | `sandbox` | halting all the computer does for agents, and taking that back |

The actor of a token is in the question's context. A policy that grants the role `person` refuses it to a caller that has an actor.

### Processes and the Pod's spec

A process in a session is refused for a Pod whose spec asks for more than the node API runs commands in, by the same rule as `exec`.

## Tokens bound to a key

A caller may hold a token bound to a key of its own (`cnf.jkt`), which nobody else can use. It is sent by `Authorization: DPoP <token>` with a proof in the header `DPoP`, and refused by `Bearer`. An unbound token is sent by `Bearer`. Nothing is set for this: the issuer decides which tokens are bound.

- **The caller reaches the node by a name in the node API's certificate**, or by the host of the endpoint that `mica-node` writes on its Sandboxes. At another name a bound token is refused. Name each node in the certificate, and use no wildcard, so that a proof holds for the node it was made for.
- **The caller's clock is right**: a proof is taken from 5 seconds before its time to a minute after it.
- **For about 5 seconds after `mica-node` starts nearly every bound token is refused** with status 401. The caller tries again with a new proof.

## What outlives what

| | A halt of the computer | A process | A session |
|---|---|---|---|
| The client's connection ends | stays | runs on, if it was started to; ends with it otherwise | ends |
| A restart of `mica-node` | stays | runs on | ends, and the client opens another |
| The VM sleeps and wakes | stays | goes on | stays |
| The Sandbox is suspended and resumed with its memory | stays | goes on | ends |
| The next VM boots anew, as where its snapshot does not match its Pod | is gone | is gone | ends |

**A halt holds agents only while sessions are on.** Turned off, `mica-node` holds nothing back: `exec` and `terminal` run again in a computer that was halted, and what a halt had stopped is not asked to end. Before you turn sessions off, look for the computers that are halted: `describe` names the role that halted one in `state.halted_by`. Turned on again, the halts of the VMs that ran on meanwhile hold again.

**A suspended VM runs on until its Pod has ended.** Once its memory is kept nothing new is begun in it, but what runs there goes on until the Pod's containers ended, `terminationGracePeriodSeconds` at most. A halt meanwhile ends the agents' processes there, and again in the VM that goes on from the memory. An outside effect of such a process, such as a request it sends, can so happen in both.

A watch or an open session does not keep a VM awake. A process that runs does.
