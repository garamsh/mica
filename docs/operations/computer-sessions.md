# Sessions with a workspace's computer

How to let programs open sessions with a Sandbox over the node API, and which rights to grant them. In a session a client runs processes that can outlive its connection, sees and uses the devices a plugin turned on, and a person can halt all that agents do in the Sandbox. What a session is and every rule of it is in [computer.md](../architecture/computer.md). Sessions are off by default.

## What it needs

- **The node API**, `node.nodeAPI.tlsSecretName` set ([cluster-install.md](./cluster-install.md) §The Secrets the operator makes first).
- **Release 26 of the runtime API** in each handler's `micad`, for the processes. The chart's node image holds `mica-node` and `micad` of the same release, so an upgrade of the chart brings both ([cluster-upgrade.md](./cluster-upgrade.md)).
- **Rights for the callers**, which nobody has at first (§The rights).
- **For a device**, `node.devices.enabled` ([cluster-install.md](./cluster-install.md) §Values) and a plugin with a driver of it in the Sandbox's list, whose entry turns the device on ([first-computer.md](./first-computer.md) §4): `display` has the monitor, the pointer and the keyboard, `sound` the speaker and the microphone, and `elements` the buttons and the text of the screen. Sessions without them have processes alone.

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
| `sandbox-sessions-agent` | `get` `describe`; `create` `agent`; `create` `process`; `create` and `delete` `halt`; `get` and `update` `monitor` and `elements`; `get` `speaker`; `update` `pointer`, `keyboard` and `microphone` |
| `sandbox-sessions-person` | the same, with `create` `person` in place of `create` `agent` |

On a device `get` is to watch it, and `update` is to control it. To let a program see the screen and do nothing to it, write a role with `get` `describe`, `create` of its role and `get` `monitor`.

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
| `sandbox.device.watch` | `sandbox`, and the action has the property `device`, such as `monitor/v1alpha1` | watching a device |
| `sandbox.device.control` | the same | controlling a device |
| `sandbox.halt`, `sandbox.resume` | `sandbox` | halting all the computer does for agents, and taking that back |

The actor of a token is in the question's context. A policy that grants the role `person` refuses it to a caller that has an actor.

### Processes, devices and the Pod's spec

A process in a session is refused for a Pod whose spec asks for more than the node API runs commands in, by the same rule as `exec`. So is a device, to watch it and to control it: who has the keyboard can run a command, and what a command shows is on the screen.

## Seeing the screen

- **Over the node API the screen comes as H.264**, in the constrained baseline profile, one access unit in each frame. Where the screen's width or height is odd the picture has one pixel more, and a client shows the size that the frame names.
- **`mica-node` makes it on the node's processors**, once for a computer however many clients watch, in the process that `node.devices.readersMemoryLimit` bounds. A screen that does not change costs nothing. These processes together have a small share of a busy node's processors, so a full node shows fewer pictures a second and holds up no VM.
- **It takes at most about 8 MiB a second** for each client, and that only while the whole screen changes all the time. A client that takes less falls behind, is left out of what it missed, and goes on with a whole picture at most once a second.

### From your own machine

`mica computer screen` shows the screen of one computer in a browser of the machine it runs on, and passes on the mouse and the keyboard:

```sh
mica computer screen --token-file token --ca-file ca.crt \
  --url https://node-1.example.com:8443/v1/namespaces/team-a/sandboxes/ws-1
```

It prints an address of this machine, such as `http://127.0.0.1:41873/…/`, and serves until you interrupt it. Open the address in a browser that decodes H.264 with WebCodecs, such as Chrome.

- **The address is the key**: whoever opens it uses the computer as you. It is reached from this machine alone, and its path is made anew at each start.
- **`--url` is the node API's prefix of the Sandbox**, at the node that runs it: the address in the Sandbox's annotation `sandbox.garam.sh/node-endpoint`, and the path of the table above. The caller needs the rights of `sandbox-sessions-person`, or those of `sandbox-sessions-agent` with `--role agent`. Without the right to control a device the page only shows, and says so.
- **The token file is read again every 3 seconds**, so a token that ends soon is renewed by whoever writes the file. A token bound to a key is not taken: the command makes no proofs.
- **What you do comes before the agents.** Your first input takes the pointer or the keyboard from them, and they have it again 10 seconds after your last one, or what `--still` says.
- **Text composed of several keys**, as Hangul is, is composed by the input method of your machine and entered as a text once it is.

## Tokens bound to a key

A caller may hold a token bound to a key of its own (`cnf.jkt`), which nobody else can use. It is sent by `Authorization: DPoP <token>` with a proof in the header `DPoP`, and refused by `Bearer`. An unbound token is sent by `Bearer`. Nothing is set for this: the issuer decides which tokens are bound.

- **The caller reaches the node by a name in the node API's certificate**, or by the host of the endpoint that `mica-node` writes on its Sandboxes. At another name a bound token is refused. Name each node in the certificate, and use no wildcard, so that a proof holds for the node it was made for.
- **The caller's clock is right**: a proof is taken from 5 seconds before its time to a minute after it.
- **For about 5 seconds after `mica-node` starts nearly every bound token is refused** with status 401. The caller tries again with a new proof.

## What outlives what

| | A halt of the computer | A process | A session | A key or a button a session holds down |
|---|---|---|---|---|
| The client's connection ends | stays | runs on, if it was started to; ends with it otherwise | ends | is let go |
| A restart of `mica-node` | stays | runs on | ends, and the client opens another | is let go |
| The VM sleeps and wakes | stays | goes on | stays | is let go |
| The Sandbox is suspended and resumed with its memory | stays | goes on | ends | is let go |
| The next VM boots anew, as where its snapshot does not match its Pod | is gone | is gone | ends | is gone |

**A halt holds agents only while sessions are on.** Turned off, `mica-node` holds nothing back: `exec` and `terminal` run again in a computer that was halted, and what a halt had stopped is not asked to end. Before you turn sessions off, look for the computers that are halted: `describe` names the role that halted one in `state.halted_by`. Turned on again, the halts of the VMs that ran on meanwhile hold again.

**A suspended VM runs on until its Pod has ended.** Once its memory is kept nothing new is begun in it, but what runs there goes on until the Pod's containers ended, `terminationGracePeriodSeconds` at most. A halt meanwhile ends the agents' processes there, and again in the VM that goes on from the memory. An outside effect of such a process, such as a request it sends, can so happen in both.

A watch or an open session does not keep a VM awake. A process that runs does, and each action on a device counts as a use of the VM.
