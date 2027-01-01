# ADR 0265: One host is served by `mica-host`, a program beside micad that shares the node agent's code, keeps each `Sandbox` in a file and gives each client a socket of its own, adding to ADR 0216 and ADR 0213 item 12

> Status: accepted
> Date: 2027-01-02

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Decided for garamsh/mica#1591.

## Context

- [ADR 0216](./0216-one-host-without-kubernetes-serves-the-computer-contract-and-takes-a-sandbox-object-and-emulates-no-kubernetes-amending-adr-0118-items-1-and-5-and-adr-0124-item-7.md) has one host without Kubernetes serve the Computer contract and take a `Sandbox`, and emulate no Kubernetes. [ADR 0213](./0213-a-computer-must-answer-only-describe-everything-else-is-a-versioned-capability-and-devices-and-processes-are-held-in-a-session-by-lease-amending-adr-0194-and-adr-0125-items-2-3-and-6.md) item 12 gives a client there a socket that opens only the computers and the roles it names. Neither says which program does it, where the objects are kept, or how a socket is asked for.
- On a cluster five programs make a computer from a `Sandbox`: the API server keeps it, the upstream controller makes its Pod, the kubelet and containerd start it, and `mica-node` turns that into Machines of micad and serves the contract. One host has the last one and micad.
- `mica-node` reads the cluster through interfaces of its own, such as `PodReader` and `SandboxWriter`, and keeps its VMs in a state file by which it takes them up after a restart. Sessions, plugins, sleep and the base calls know no Kubernetes client.
- A unit imports no other unit ([structure.md](../structure.md)), so code of `mica-node` can be shared only inside the module `host/`.
- micad stops every VM when its client has not renewed the fencing deadline, so that no Machine runs on two nodes. The deadline counts the time a computer is suspended. `mica-node` renews it to 5 minutes ([ADR 0195](./0195-mica-node-arms-each-handlers-fencing-deadline-before-it-serves-the-shim-and-renews-it-a-quarter-length-apart-so-a-vm-outlives-the-node-agent-by-at-most-one-length.md)), so a laptop closed for longer would stop every VM when it is opened.

## Decision

1. **One host is served by `mica-host`, a program of its own beside micad**, in the module `host/`. It is the only client of the micads it is given. It runs no part of Kubernetes and holds no Kubernetes client.
2. **It is `mica-node`'s code with two other ends.** The VMs' records, the base calls, sessions, devices, plugins and sleep are the same packages, so a computer of one host and one of a cluster answer a client by the same code. In place of the API server it has a store on disk, and in place of the kubelet, containerd and the upstream controller a keeper in the same process, which creates, starts and deletes a computer's VM and containers from its `Sandbox`. What is for a cluster alone is not started: templates, warm pools, claims, `SandboxSnapshot`s, the node's Lease, the wake ports and the shim API.
3. **Each `Sandbox` is one file**, `<state_dir>/sandboxes/<namespace>/<name>.json`, replaced whole and written through to the disk before a call is answered. It holds the object, its uid and resource version among it. The uid also names the computer's Machine and containers at micad. A `Sandbox` holds the values of its environment variables as they were written, so `<state_dir>` and all that is in it can be read by `mica-host`'s own user alone.
4. **The object says what is wanted, and the keeper brings the host to it**, at each change, at its start and when a VM or container ends.
   1. Each step is recorded before the next one, and each has a name that follows from the record. A step that is done again is the same step at micad, so `mica-host` killed at any moment loses no computer and makes none twice.
   2. A delete is written on the object first, as `deletionTimestamp`, and the file goes last. A computer whose delete had begun is deleted after a restart, and no other is: a VM that no object names is left alone and named in the log.
   3. A container that ends is started again as the Pod template's `restartPolicy` says. A VM that ends, with its host too, is started again on its disk, and its containers on theirs: a computer has one Machine for its life, where a cluster gives it a new Pod.
5. **A field is served or refused by its name.** A refusal is the whole object's, before anything is made, and names the path of each field. A field is served also where its value asks for what one host does anyway, such as `automountServiceAccountToken: false`. An annotation of the group `sandbox.garam.sh` is held to the same rule; another is kept and not read. Claims, `service`, Secrets and ConfigMaps, every field that places a Pod, the kubelet's probes and `EgressPolicy` are refused. So is every field that gives a container a part of the host: its files (`hostPath`), its network (`hostNetwork`, `hostPort`, `hostIP`), its processes and their memory (`hostPID`, `hostIPC`), its devices (`volumeDevices`, `resourceClaims`), and `privileged`. Whoever opens the administration socket may make and delete every computer, and opens the host itself by none of them. A test walks the types of the `Sandbox` and the Pod, and fails for a field nobody has decided on.
6. **The Pod template's `runtimeClassName` names the micad**, as on a cluster; `mica-host`'s configuration gives the socket of each. A `Sandbox` with none, or another, is refused.
7. **`operatingMode: Suspended` is the sleep on disk, held.** The VM's memory and disk are kept by micad and its memory is given back, and no call wakes it until the mode is `Running`. A VM that micad cannot keep so stays paused in memory, and the object's condition says it.
8. **The fencing deadline is armed for a year**, as [ADR 0162](./0162-there-is-no-mode-without-the-fencing-deadline-a-standalone-or-development-client-arms-it-once-with-a-long-length-which-the-node-holds-as-the-furthest-expiry-its-clock-can-count.md) has a client do that stands alone, and again at each start and each quarter of it. No other node can run one host's computers, so the deadline guards nothing there.
9. **Programs reach `mica-host` on one administration socket.** It serves HTTP with JSON, and its contract is a library of its own, `lib/hostapi`, at the stage `v1alpha1`. Who can open the socket may do everything, as at micad's, so its mode and group are the operator's.
   1. A `Sandbox` is put, read, listed and deleted by namespace and name. A put of an object that is there changes its `operatingMode`, labels and annotations, and a change of its Pod template is refused. So a put can be repeated. One that names a uid or a resource version is refused when the object's is another.
   2. A client socket is put, read, listed and deleted by its name.
10. **A client socket names its computers and its roles, and is the client's credential.**
    1. It is an object like the `Sandbox`, a file in `<state_dir>/sockets/`: the computers, each by namespace and name, the roles, `agent`, `person` or both, and the user and group that may open it. It may name a computer that is not made yet. It names a name and not a uid, as a cluster's policy does, so it opens also the computer that is made under a name after the one before it was deleted. Nothing widens by itself: there is no pattern for every computer, and no default role.
    2. It is served at `<socket_dir>/<name>/computer.sock`, mode `0600`, or `0660` where it names a group, in a directory of its own, so a box can be given the directory and keeps it through a restart.
    3. Every connection on it is one caller, by the socket's name. What the contract asks the policy, the object answers: any call and action on a computer it names, a role only if it names it, and everything else is refused as by a policy. It is asked again at each renewal, so a changed object ends a lease within one renewal. Deleting it ends its connections.
    4. The contract on it is what it is on a cluster, with HTTP/1.1 and HTTP/2 without TLS, and frames by descriptor ([computer.md](../computer.md)).
11. **The configuration is one JSON file**, `/etc/mica/host.json`, in the form of micad's: an unknown field is refused, and a secret is never in it.

    ```json
    {
      "socket": {"path": "/run/mica-host/host.sock", "mode": "0660"},
      "socket_dir": "/run/mica-host/clients",
      "state_dir": "/var/lib/mica-host",
      "runtimes": {"mica-computer": "/run/micad.sock"},
      "trust_policy": {"requireSignature": true}
    }
    ```

    `trust_policy` has the form of a `TrustPolicy`'s spec, and absent means what a cluster with none means. The egress gateway's settings get a field of their own when it joins ([ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md) item 8).

## What this amends

- ADR 0216: nothing. This says how its three items are built.
- ADR 0213 item 12: a client gets the socket, not another credential. Callers over a network are a later part of [#1086](https://github.com/garamsh/mica/issues/1086).
- ADR 0195: its items are `mica-node`'s. On one host item 8 holds.
- The Computer contract, the runtime API and what the chart installs are unchanged.

## Consequences

- Until the gateway joins, a computer of one host has no way out to a network ([ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)). An image is pulled by micad, so it needs none.
- A change to a session, a device or a base call reaches both at once, and the same suite runs against both.
- `mica-node`'s code that reads a container from an OCI specification is split from the part that makes it, since one host has no containerd to write one.
- A stopped `mica-host` leaves its computers running, and nobody can reach or delete them until it is back.
- A client socket outlives the computers it names. Whoever deletes a computer for good deletes its sockets too, or changes them to name it no longer; otherwise their clients reach the next computer of its name.
- Two programs on one host share `mica-host`. A program that should see only its own computers gets a client socket, and not the administration socket.

## Signs the decision was wrong

- A field of the cluster has to be understood by the keeper in a way the kubelet does it, again and again: then running the kubelet's own code would have been less.
- `mica-node` and `mica-host` need different behaviour inside the shared packages, and these fill with questions about which of the two runs.
- Clients ask the administration socket for rights that are narrower than everything.

## Options considered

- **A mode of `mica-node`.** One binary, but its flags, its checks and its package are a node of a cluster's, and each of them would ask which mode it is in. The shared packages give the same saving.
- **In micad.** It names no client and knows no `Sandbox` ([runtime.md](../runtime.md)). The contract's code would have to be moved there, and a cluster's nodes would carry it.
- **The upstream controller and a small Kubernetes store.** Refused by ADR 0216.
- **Adam or garam each make computers at micad themselves.** Each would write the sessions, the devices and the rights again.
- **A database for the objects**, as micad has one. There are tens of objects, each read and written alone. Files can be read by a person and need no migration of a store's own format.
- **The sockets named in the configuration file.** A program that makes a computer for each of its bots needs a socket for it at once, without an operator and a restart.
- **A socket for each computer and role, or a token in place of a socket.** A client with three computers would hold three connections' worth of paths, and a token can be copied to where its box cannot be seen. A socket in a box's own directory cannot.
- **Any annotation ignored when one host does not know it.** That is Kubernetes's way, and an `egress-policy` that nobody reads is then a promise broken in silence.
