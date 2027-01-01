# MICA v0.5.0

The target of MICA v0.5.0: the Computer and Driver contracts, the computers MICA makes, their speed and the order of the work.

The owner accepted this design on 2026-12-22. A number marked **T** is a target and one marked **M** was measured; a measured number here is provisional, most of them taken while other jobs ran.

What `dev` has of it is in the other responsibility documents, which the left column names, and the right column is what is still missing. On a cluster the operator turns sessions and devices on ([computer-sessions.md](../operations/computer-sessions.md)).

| Built | Missing |
|---|---|
| The Computer contract, its fake and its suite, and the session with its processes and six devices, from the node agent, on a Unix socket and over WebSocket ([computer.md](./computer.md)) | its names as `v1beta1`; `copy` and the capability specification in this repository |
| The Driver contract and its suite, the drivers of the screen, the pointer and the keyboard on X and on a Wayland compositor, of sound and of the elements, on both VMMs, and the plugins `display`, `sound` and `elements` ([device-driver.md](./device-driver.md)) | a plugin with the Wayland compositor; `touch`, `camera` and `clipboard`, which MICA v0.5.0 does not have |
| On a cluster: the whole way from a bare machine to a screen ([first-computer.md](../operations/first-computer.md)) | One host without Kubernetes ([#1086](https://github.com/garamsh/mica/issues/1086)) |
| The gateway as each computer's only way out (§sluice, the door of each box) | sluice's settings in MICA's own configuration on one host; a write token for a place after a person's yes |
| Restore by a later VMM version that the release names, and the upgrade from the release before ([cluster-upgrade.md](../operations/cluster-upgrade.md)) | an open-source licence (§Open questions) |
| `display/v1` and `plugins/engines`, as before | their removal, after garam's screen page uses the session and Adam's images have the engines |
| Measurements on CI's runner | those of a quiet machine and of the whole path with Adam ([#1358](https://github.com/garamsh/mica/issues/1358)) |

## Current decisions

### The shape

| Project | Is | Does not |
|---|---|---|
| garam | manages many agents: who they are, what they may do, their work, conversations, people's approvals | run a brain loop, touch a device |
| [Adam](https://github.com/garamsh/adam/blob/dev/docs/architecture/README.md) | one body for one agent: a core that keeps devices, routes events and halts, with brains, connections and checkers as plugins | manage many agents, make computers, hold keys, train, know garam |
| MICA | makes computers and gives access to them: commands, files, chosen devices, sleep, wake, copy | hold a brain, know what uses it, decide what a user may do beyond asking the policy server |
| [sluice](https://github.com/garamsh/sluice) | the door built into every box we close, a MICA computer or an OS sandbox: allowed hosts, keys put in outside the box, records. A part of those products, in a repository of its own | stand under everything as a layer; see commands or clicks; stop what a phone or a robot does on its own network |

- Dependencies go one way: garam, then Adam, then MICA's published contract. MICA and Adam each include sluice. MICA imports nothing of garam or Adam and works alone, with a person or a script and no Adam. MICA is not made for AI only.
- MICA owns two contracts. **Computer** is between any client and a MICA computer: HTTP for calls, a session for devices and processes. **Driver** is between MICA and a device's program: a declaration in the plugin config and a protobuf stream. Adam owns the Body and Plugin contracts.
- The Computer contract is MICA's own, for any client. Adam's kinds of device are not in it, and Adam's messages and MICA's are defined separately: Adam says what a screen or a pointer is to a brain, whatever stands behind it, and MICA says how its own computers are used, by anyone. Adam joins MICA by a connection plugin that translates ([ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)). Both sides use the same outside standards (pixels of a named picture, evdev key codes with the text beside them, nanoseconds, PCM), so translating is renaming, not computing.
- A MICA computer, Adam's PC sandbox, a phone, a robot and another VM each keep their own protocol and are joined to Adam by a connection plugin of their own. None of them has to know Adam.
- Rust for the programs in the guest (device programs and the guest agent: frames, memory shared with a hostile guest). Go for the daemon, node agent, shim, controller and command, which are not in the inner loop and use the Kubernetes and containerd libraries.
- What MICA has stays the base: Firecracker (`mica-light`) and Cloud Hypervisor (`mica-computer`), `Sandbox` objects on Kubernetes, the node agent, snapshots, sleep and wake, the workspace plugin format, and sluice as each computer's door. With no device turned on it behaves as today.

### The Computer contract

The present Computer contract is the capability specification, garam's [`specs/sandbox-capabilities`](https://github.com/garamsh/garam/tree/dev/specs/sandbox-capabilities). It moves to this repository, history kept, after garam 0.1.0; the name `sandbox.garam.sh` stays. Devices are new capabilities in it, so v1 clients go on working ([ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)).

| Part | What it holds |
|---|---|
| `describe` | the only thing every computer must answer: who it is, its capabilities with versions, sizes, formats, state; everything else is a capability. A client needs a URL and a credential; a `Sandbox` annotation and a `RuntimeClass` are how Kubernetes hands those out, not part of the contract |
| Base capabilities | `exec`, `terminal`, `files`, `ports`, `sleep` (wake and pause), as in node API v1. MICA has them |
| `session/v1alpha1`, `session/v1beta1` in MICA v0.5.0 (§Compatibility and conformance) | the client acquires devices for watching or for control and gets a lease; observations, actions, results and stop then flow. Protobuf, two bindings |
| `process` (in the session) | start a command with a key, write its input, read its output from a cursor, signal its group, attach again after a lost connection, and say at the start whether it ends with the lease. It is the main hand of a brain that works by commands; `exec` stays as the short form |
| Devices | `monitor`, `pointer`, `keyboard`, `touch`, `speaker`, `microphone`, `camera`, `clipboard`, `elements` (the tree of the buttons and text that the screen shows, read over AT-SPI: [ADR 0257](./adr/0257-the-elements-of-a-screen-are-what-it-shows-read-over-at-spi-from-every-program-the-browser-too-and-a-tree-is-an-observation-for-the-pointer-as-well-as-for-its-nodes.md)), each its own capability and version. MICA v0.5.0 builds `monitor`, `pointer`, `keyboard`, `speaker`, `microphone` and `elements`; the other names are kept. The list of picture formats is part of `monitor` |
| States | `snapshot`, `restore`, `copy` (many computers from one saved state) |

A position is in pixels of a named observation. The computer converts, so scaling never reaches the brain.

#### Events in a session

Every event carries its stream, sequence number, when it happened, when it arrived, clock, generation, cause (the events that led to it), source and trust. A client sees a gap from the sequence number. Exported events use CloudEvents names; the session does not carry that envelope. Large data never travels in an event: the event holds a reference, a shared memory slot on the same machine or a media stream elsewhere, and a slow reader gets the newest frame and cannot hold back the writer.

| Class | Rule when the reader is slow | Example |
|---|---|---|
| stop | never queued, own channel | halt, release |
| control | first; only the latest for each device or lease is kept, so it is bounded | lease lost, plugin gone |
| action, result | in order per device, never dropped, the sender is told to wait | click, command, its end |
| state | latest value only | pointer position, screen frame reference |
| stream | in order, bounded, a gap is marked | sound, command output |
| log | dropped first, counted | trace |

What a screen, page or file says is marked untrusted from its source to the brain.

#### Actions and stop

- An action names its device, type and arguments, the observation it was decided from if there was one, how long it is valid, a key that makes a repeat harmless, and the epoch of its output.
- Each device says which actions need an observation, and such an action is refused without one.
- MICA checks every action it receives: its form, ranges and expiry, and the observation's generation (a resize, a wake or a person's touch raises it); where the device supports it, that the target region has not changed since.
- The answer is accepted or refused, then progress, then one end: done (with what was really applied), failed, cancelled, expired or **uncertain**. An uncertain action is never repeated; the client looks again.
- Rights are decided when a device is acquired, not at each click, by the policy server (OpenID AuthZEN), or by the cluster's RBAC or the built-in rule where there is none ([ADR 0125](./adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md)). Each renewal of a lease carries the credential the client has: a token, a certificate or the scoped socket. The computer checks the binding where the token has one and asks the policy again, so a lost right ends the lease within one renewal. An open `exec` or terminal of the present API outlives a lost right; `process` under a lease is the form that does not.
- **Cancel** stops one action. It may be refused or come too late.
- **Halt** empties the queues and makes devices neutral (keys and buttons up, command groups signalled, a motor as its driver defines). It stays halted until `resume`. Stop has its own channel and every action carries an epoch. It has two scopes:
  - A client halts its own session: its devices go neutral and its processes are signalled.
  - A person, or whoever holds the right, halts the computer: every agent session is halted, agents' `exec`, `terminal` and `process` are ended, and new ones are refused. Programs that already run on their own in the guest go on unless the computer is paused.
  - What a person halted, only a person resumes.
- **Watchdog in the device**: a lease that is not renewed makes the device neutral by itself, with client, brain and network dead. A device declares the longest time without a fresh command while it moves, what each continuous value does then (hold, zero or a named safe state), and whether it must be re-armed. The device program enforces it, and the conformance suite kills the client and the device program in turn.
- **A person at the device wins at once.** `acquire` states a role, person or agent, that the policy has to grant. A person's first input raises the generation, releases the agent's held keys and refuses its later actions until the person releases, or has been still for a time the lease names. A person's precedence holds for the session, not for programs already in the computer: an agent with `exec` can inject input inside the guest. The sure ways are halt and pausing the computer.
- A software stop is not a safety-rated emergency stop. A machine that can hurt someone needs its own.

### The Driver contract and the drivers

A driver is a workspace plugin whose config also declares its devices: a kind, version, settings and the socket it serves. A third party writes one with the same tool as any plugin. The evidence lists what the guest kernel, the Driver port and the plugin format need first ([evidence/drivers.md](./evidence/drivers.md) section 9) ([ADR 0214](./adr/0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md)). Both VMMs work the same way:

- Pixels cross in memory that the guest and the host both map (a virtio-pmem device), everything else over vsock. vhost-user is not used.
- `monitor` is Xvfb with a capture program that pushes changes. `pointer` and `keyboard` inject with XTest. X reports one redraw in several parts; the driver gathers them before it sends, at a cost not measured. The second implementation, built in step 8 ([#1376](https://github.com/garamsh/mica/issues/1376)), is the Wayland compositor sway, whose frame is the end of a redraw; its loop is tied to its refresh ([ADR 0259](./adr/0259-the-screen-drivers-run-a-second-time-on-sway-over-the-protocols-of-wlroots-and-a-picture-is-whole-when-the-compositor-says-so.md)).
- Sound and camera go through PipeWire in the guest.
- The guest is not trusted. The host takes sizes from the message, checks them, copies the pixels out into its own sealed pool, and only then hands out a reference. It decodes nothing from a guest outside a confined process.
- Who holds a device, and a person's precedence, are decided on the host, since the user of a computer may be root in it. That precedence does not reach programs already in the computer (§Actions and stop).
- With no driver on, no process starts and no shared memory is made.
- The present `display/v1`, one VNC link for screen and hands, stays beside the new devices until garam's screen page uses them, and is then removed.

### Session bindings

[ADR 0215](./adr/0215-the-session-has-a-unix-socket-binding-on-one-host-and-a-websocket-binding-over-a-network-and-webrtc-can-join-later-as-a-third-amending-adr-0118-items-13-and-18.md).

| Where | Binding |
|---|---|
| Same host | a Unix socket; MICA hands its frame slots as sealed, read-only descriptors and takes a slot back when the client releases it |
| Over a network | WebSocket, which browsers and today's terminal call already use, one connection for control and one for media so video never delays a stop; video is H.264, made on the host once for a computer's screen. A browser's page goes through a program of its own server |
| Later, for poor networks | WebRTC can join as a third binding |

On a cluster, garam asks for a body on its computer's node as a preference, not a condition.

### One host without Kubernetes

MICA serves the same Computer contract there and takes the same `Sandbox` object to make a computer. It does not emulate Kubernetes: no Pods, claims or upstream controllers on a PC, so a Pod manifest cannot be used there as it is ([ADR 0216](./adr/0216-one-host-without-kubernetes-serves-the-computer-contract-and-takes-a-sandbox-object-and-emulates-no-kubernetes-amending-adr-0118-items-1-and-5-and-adr-0124-item-7.md)).

`mica-host`, a program beside micad, serves it ([ADR 0264](./adr/0264-one-host-is-served-by-mica-host-a-program-beside-micad-that-shares-the-node-agents-code-keeps-each-sandbox-in-a-file-and-gives-each-client-a-socket-of-its-own-adding-to-adr-0216-and-adr-0213-item-12.md)). It shares the node agent's code, keeps each `Sandbox` in a file, refuses by its name what one host cannot serve, and gives each client a socket that opens only the computers and the roles it names.

It is in MICA v0.5.0, built as a part of step 3 after the session ([#1086](https://github.com/garamsh/mica/issues/1086)), before Adam and MICA are joined on one PC.

Adam's PC sandbox, without a VM (bubblewrap on Linux, Seatbelt on macOS), lives in adam as a connection plugin with commands and files. It does not serve MICA's contract ([ADR 0217](./adr/0217-the-desktop-os-sandbox-belongs-to-adam-engine-plugins-move-to-adams-images-and-mcp-is-an-adapter-at-the-computer-contracts-edge-amending-adr-0123-adr-0124-items-2-7-and-9-and-adr-0183-item-1.md)). MCP is not the inner contract; an MCP adapter at the Computer contract's edge is added if a client wants one.

### Computers, identity and network

- A token names the owner (`sub`) and the agent acting (`act`), for one audience, for 10 minutes, bound to a key the gateway holds (the bot identity standard of 2026-12-21). Alone, Adam and MICA use a local socket's peer identity or an operator's CA.
- On one host, a client does not reach every computer of a user just because its peer identity is that user's. MICA gives a client a credential, or a socket of its own, that opens only the computers named and only the roles named; Adam's connection gets the role agent only ([ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) item 12).
- The body and its computer are two identities with separate rights. The body may reach its models and its computers.
- No key is in a body, plugin or computer: the box's sluice puts it in. There are two exceptions. A key inside a raw TCP protocol sits in the computer, since a tunnel cannot put it in. A subscription login is the other: the person signs in themselves, on their own PC or inside the workspace, and we never relay it or take it out of the computer it was made in ([ADR 0119](./adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) item 2).
- A captured engine can send the person's login to any host it is allowed.
- A computer's own sleep and local snapshots hold a login made in it. `copy` and an exported snapshot are refused for a computer of the kind *engine inside*. MICA cannot see a login made in another computer: a copy carries whatever is in it, and the documents say so.
- A Sandbox says that its computer is of that kind by the annotation `sandbox.garam.sh/engine-inside`, which is never taken off. A caller sets it for an engine in the image, and `mica-node` before it turns on a plugin that is an engine ([ADR 0256](./adr/0256-a-sandbox-with-an-engine-inside-carries-an-annotation-that-is-never-taken-off-which-mica-node-sets-before-it-turns-on-an-engine-plugin-and-no-sandboxsnapshot-is-taken-of-it-amending-adr-0169-item-3.md)).
- A copy is a new computer with an identity of its own.

A computer is of one of two kinds:

| | plain | engine inside |
|---|---|---|
| For | every brain outside the computer | Claude Code, Codex |
| Model hosts | none | one named route, with a list of models and a spending limit |
| Login of a subscription | never | only one the person makes there themselves |
| Shared with another brain | allowed | never |
| If a page captures it | gains no model and no other computer | can spend on that route up to the limit; accepted |

An engine in an *engine inside* computer runs its own commands: they pass no checker of Adam's, and what they did arrives as a report. Its permission question becomes an `ask`, but the answer is advice to the engine and not a wall. What holds is that the gateway gives out a write token for a place (a push, say) only after a person's yes, once and for a short time.

### sluice, the door of each box

[ADR 0219](./adr/0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md). A *box* is something we close: nothing in it reaches a network except through its sluice. Who installs MICA gets sluice with it, on a cluster and on one host, and sets it in MICA's own configuration; the person sees one product with a door, not a gateway to install.

A MICA computer is such a box, holding the computer's programs and an engine of the kind *engine inside*: the VM closes it, the node sends its traffic to the gateway and drops the rest, and its door is MICA's sluice. The boxes of a body, on a PC and in a cluster, are Adam's: [boxes.md](https://github.com/garamsh/adam/blob/dev/docs/architecture/boxes.md).

- **One process, many boxes.** One sluice for each product on a machine (Adam's on a PC, MICA's on a host or node) serves all its boxes, each with its own socket or VM address, rules, keys and records. One process for each box would hold the same keys many times and cost memory for every idle box; the price of sharing is that a fault or a break-in there touches all boxes of that machine. On a cluster the body's boxes use the node's sluice, which MICA's chart installs, each by a socket in its one container ([ADR 0261](./adr/0261-a-container-of-a-pod-that-is-not-a-vm-gets-its-gateway-socket-through-an-ephemeral-csi-volume-that-names-its-egresspolicy-amending-adr-0174-items-2-and-7.md)); without MICA, Adam's own chart brings it. Adam and MICA on one PC each run theirs.
- **No second way out.** Built: nothing a computer opens leaves it but to the gateway, which takes any TCP but port 25, for a program that knows no proxy too ([ADR 0262](./adr/0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)). No policy and no setting of a node opens a direct way, and on a node without a gateway a computer reaches nothing. UDP stays dropped.
- **No box without a door.** Built: the chart always installs the gateway, with a key prepared or without ([ADR 0260](./adr/0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md)). A computer that shall reach nothing has an empty policy.
- **On one host**, sluice's settings are a part of MICA's own configuration file, with the same meanings as the chart's `gateway` values. The file's form is [ADR 0264](./adr/0264-one-host-is-served-by-mica-host-a-program-beside-micad-that-shares-the-node-agents-code-keeps-each-sandbox-in-a-file-and-gives-each-client-a-socket-of-its-own-adding-to-adr-0216-and-adr-0213-item-12.md) item 11's.
- **What is not in a box has no sluice.** A phone's or a robot's own network use, and that of a person's own PC outside the sandbox, is not limited, seen or recorded by us. Its own protections are all there is. The documents for users say this where such a device is attached.
- **Work in sluice this needs**: a tunnel for any TCP protocol to a named address, for a program that knows no proxy too, a plugin of a body as a workspace of its own, a write token for a place given out only after a person's yes, a WebSocket with a key put in (today it answers 501, and realtime models need it), and running as a part of Adam on a PC, which then writes its table and seals its keys.

### Sleep, wake, copy and failure

| What happens | What MICA does |
|---|---|
| Computer idle | sleeps by its own rule; a watch alone does not keep it awake, and an open `ask` does not either. The capability says so, since node API v1 counts every call as use. `acquire`, a look and the base calls wake it; a device action on a sleeping computer is refused as `asleep` |
| Computer wakes or is copied | generation raised, streams reopened, first frame sent; the client looks before it acts. The host makes a new empty shared file, reconnects, asks for a whole frame and releases every key |
| Device program dies | device neutral, running actions uncertain, restart with growing delay |
| Client or its core dies | leases run out in the devices |
| Network to the computer lost | the same as a lease lost; no queued click is delivered late |
| A sluice down | nothing leaves the boxes of that product on that machine, so brains that call a model wait; local work goes on. It is started again by the product it belongs to |

### Speed

One machine, otherwise idle. Every measured value is provisional and most were taken while other jobs ran.

| Part | p50 / p99, T | Seen so far, M |
|---|---|---|
| Halt until the device has it, beyond the running action | 0.1 / 1 ms | 0.95 / 4.7 ms, busy PC, on the core side only (adam's spike, not through MICA) |
| Pixel changes in a computer until the host has it | 2 / 10 ms | 0.5 / 10 to 16 ms, busy |
| Host until the app gets the click | 0.5 / 5 ms | 0.2 / 3 to 5 ms, busy |
| Click, redraw, seen | 3 / 15 ms | 1.2 / 8 to 11 ms, busy; on X11 this is the first damaged part, not the whole redraw |
| Click, redraw, seen, with H.264 as a network binding sends it: the driver's target on one host, network time not measured | 15 / 40 ms | encoded H.264 reached the host in 7.3 / 22 ms (Firecracker) and 7.4 / 36 ms (Cloud Hypervisor) on the same machine |
| Speaker sample to the host | 6 / 15 ms | CI's runner, from a PulseAudio program in the computer to the client of a session: 11 to 13 / 14 ms. A drivers' test of the same program says 8 ms of its 11 to 13 ms are what the sound server keeps for it ([evidence/drivers.md](./evidence/drivers.md) section 7) |
| First whole frame after a wake | 200 / 500 ms | not measured |

The whole path through both projects (brain, core, session, MICA, driver and back) is not measured, on one host or over a network. Its target is 5 / 25 ms on one host.

What the measurements decided for MICA, with the numbers in [evidence/drivers.md](./evidence/drivers.md): a frame reaches the host in 1.2 ms through shared memory against about 4 to 7 ms through vsock; click until the first redrawn part was seen took 1.2 ms against 55 to 66 ms with today's VNC; and stop has its own channel (0.95 ms against 142 ms behind 1,000 queued actions, in adam's spike). Every loop is one OpenTelemetry trace with a span per part. A benchmark with an empty brain, mostly Adam's, runs in CI for regressions and on a fixed machine for the numbers.

### Compatibility and conformance

- Protobuf with a breaking-change check in CI that blocks a break in beta and `v1` names, and for alpha names runs and reports without blocking: `make breaking`, against the commit a branch left. An unknown field is refused in an action and in a request, and ignored in an observation and in an answer. Unknown names are ignored in observations and answers. The present v1 capabilities keep today's rules: the node API already refuses an unknown field in an exec request and a file patch.
- Each capability has its own version, and its name carries its stage: a new contract or capability begins as `v1alpha1`, becomes `v1beta1` in MICA v0.5.0 and `v1` in 1.0.0. The session is `session/v1alpha1` while it is built and `session/v1beta1` in MICA v0.5.0, and the protobuf packages of the Driver and Computer contracts are named the same way ([ADR 0224](./adr/0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md)).

| Name | What may change |
|---|---|
| alpha | anything, and the name may go, in any release, with no overlap; both sides pin the exact release |
| beta, from MICA v0.5.0 through 0.x | what would break a caller gets a new name (`v1beta2`), and the old name works beside it for one minor release; the release notes name each such change and what a caller does |
| `v1`, from 1.0.0 | contracts proven in use become `v1`, and their last beta names work beside them for two minor releases; from then on a new version stands beside the old for two minor releases. A contract not yet proven stays a beta and says so |

- Within one beta or `v1` name, only what these compatibility rules call compatible changes.
- An Adam kind without two devices that differ in nature stays an alpha, in Adam's target release too ([compatibility.md](https://github.com/garamsh/adam/blob/dev/docs/architecture/compatibility.md)).
- What is `v1` today keeps its name and its promise: the capabilities garam's connector uses now (`node-api/v1`, `suspend-memory/v1`, `claim-volume/v1` and the others of the capability specification). The objects of `sandbox.garam.sh` keep their names and their promise too. `display/v1` still ends as §The Driver contract and the drivers says, after garam's screen page has moved.
- An upgrade in 0.x is from the minor release before, as [cluster-upgrade.md](../operations/cluster-upgrade.md) says, and files in volumes are kept. This does not promise that the memory of a suspended computer outlives an upgrade ([#1364](https://github.com/garamsh/mica/issues/1364)).
- A black-box conformance suite is published for each contract, with a fake of the other side.
- MICA v0.5.0 has two implementations of the Driver contract, Xvfb and a Wayland compositor. The rule of two production implementations before a stable v1 ([interfaces.md](../convention/interfaces.md)) belongs to 1.0.0.
- The Computer contract has one server by nature, MICA. It has a fake that passes the suite, a black-box suite and three independent callers, all in MICA v0.5.0: the `mica` command, garam's screen page and Adam's connection. This is a recorded exception to the rule of two production implementations ([ADR 0213](./adr/0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md)).
- Adam's connection tests its translation against MICA's published fake, for the MICA release it pins and every night for the latest.

Recording is not in MICA v0.5.0: a recorder is one more subscriber of the events, and the format to write is MCAP.

### What moves

| From | To |
|---|---|
| garam `specs/sandbox-capabilities` | this repository, history kept |
| this repository's `plugins/engines` | Adam's images |
| this repository's `plugins/display` | removed after garam's screen page has moved to the session |
| garam's screen page and terminal path | stay in garam, as clients of the session |

### Order

Each step ends with something that runs, and garam works after each. The whole order, all projects, is in adam's [order.md](https://github.com/garamsh/adam/blob/dev/docs/architecture/order.md). MICA's part:

| Step | MICA's part | Issues |
|---|---|---|
| 0 | this design, its evidence and its records; issues rewritten; the rename to MICA ([ADR 0212](./adr/0212-the-project-is-mica-its-daemon-micad-and-its-command-mica-with-no-alias-of-an-earlier-name-and-a-node-of-v0-1-x-is-emptied-and-installed-again-amending-adr-0188-item-7.md)). No product code | |
| 1 | the Computer and Driver contracts, their fakes and conformance suites; the capability specification moves here; the licence is chosen, since others need it to use the suites | [#1371](https://github.com/garamsh/mica/issues/1371) |
| 3 | the session with `process`, `monitor`, `pointer` and `keyboard` on both VMMs, sleep and wake, tested by MICA's own command line; after the session, one host without Kubernetes; `display/v1` stays. Can run beside Adam's step 2 | [#1372](https://github.com/garamsh/mica/issues/1372), [#1373](https://github.com/garamsh/mica/issues/1373), [#1374](https://github.com/garamsh/mica/issues/1374), [#1086](https://github.com/garamsh/mica/issues/1086) |
| 4 | Adam uses a MICA computer through its connection plugin, and the whole path is measured | |
| 6 | garam moves over: the screen page onto the session, then `display/v1` is deleted | |
| 7 | sound and `elements`; copies of computers; WebSocket with keys in sluice | [#1375](https://github.com/garamsh/mica/issues/1375) |
| 8 | MICA v0.5.0: conformance, the screen driver's second implementation on a Wayland compositor, restore across a VMM change, upgrade from the release before, documents | [#1376](https://github.com/garamsh/mica/issues/1376), [#1364](https://github.com/garamsh/mica/issues/1364) |

The goal is [#1377](https://github.com/garamsh/mica/issues/1377). One host without Kubernetes needs [#1371](https://github.com/garamsh/mica/issues/1371) and [#1373](https://github.com/garamsh/mica/issues/1373).

## Rationale

The reasons and the options each decision rejected are in ADRs 0213 to 0219, and those of the names, the compatibility promise and the target's version in [ADR 0224](./adr/0224-a-contracts-name-carries-its-stage-and-the-target-called-v1-0-0-is-mica-v0-4-0-amending-adr-0213-item-4.md). The ones with no ADR of their own:

| Not chosen | Why |
|---|---|
| Brain and checkers inside the computer | what runs in the computer could change a checker, and the computer would have to be awake to think. Anthropic's [Managed Agents article](https://www.anthropic.com/engineering/managed-agents) (2026-04-08) describes separating the two and reports a much shorter time to the first answer |
| One repository for body and computer | MICA serves people and programs that use no AI; the two have two release rhythms and two security boundaries |
| MCP as the inner contract | requests and answers in text; no stop, no frames, no order |
| ROS 2, Zenoh, dora or iceoryx2 as the base | each ties the contract to its runtime; a plugin can bridge them. One iceoryx2 run also skipped events in the spike, cause not looked into |
| A central message broker | one more hop and one more thing to fail between two processes on one machine |
| VNC as the device contract | screen and hands on one link, no observation number, a 55 ms loop |
| Fields reserved for training | training happens elsewhere (the owner, 2026-12-22) |

## Open questions

- p99 on a quiet machine, the first frame after a wake, and 1, 4 and 8 copies are not measured. CI's runner has measured the memory of 1, 4 and 8 copies ([workspace.md](./workspace.md)), the element tree ([evidence/elements.md](./evidence/elements.md)) and the sound of the speaker and the microphone ([evidence/drivers.md](./evidence/drivers.md) section 7). The tests are on the branches `spike/drivers` here and `spike/fast-path` in adam; the commands are in [evidence/drivers.md](./evidence/drivers.md) section 12.
- What Adam's connection adds to the path is expected to be about 10 µs each way and is measured in step 4.
- This repository carries no open-source licence ([ADR 0085](./adr/0085-mica-carries-no-open-source-licence-and-its-packages-and-the-images-sbom-declare-its-own-code-licenseref-proprietary-amending-adr-0080-item-1.md)); step 1 chooses one.
