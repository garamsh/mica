# ADR 0261: A container of a Pod that is not a VM gets its gateway socket through a resource claim that names its EgressPolicy, amending ADR 0174 items 2 and 7

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Decided for garamsh/mica#1572. Not built.

## Context

- [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md) item 5 gives each plugin container of a body the gateway of its node, sluice, through a Unix socket mounted in it alone. How the socket gets there was left open.
- The containers of a Pod share one address, so the gateway cannot tell them apart by it. The namespace is at the Pod Security level `restricted`, which refuses `hostPath`.
- sluice already serves this: a workspace of its table may be known by its sockets, with rules, secrets and records of its own (garamsh/sluice at `dca580c5ad3c0253c92b81d16e30417d037c5f19`, `docs/architecture/egress.md`). The node agent, `mica-node`, writes that table whole and is its one writer ([ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 6).
- Kubernetes has a way for a node's program to give one container something: Dynamic Resource Allocation (DRA). It cannot be turned off in 1.35, the oldest release the chart takes, and containerd 2, which MICA requires, reads its device files by default.
- The way was tried on 2026-12-31 in CI, on a node made for it (k3s v1.36.8+k3s1, containerd 2.3.8), with a small driver that listens in the gateway's place, in a container that is not privileged and has no capability. The program is on the branch `spike/1572-container-socket` at `ff9fd9f99de49750410c9233fa17e3bf644eeaf2`, its runs are 53054832757 and 53055806411. "Tried" below means there. sluice and `mica-node` were not part of it.

A *door* below is one container's directory with its sockets.

## Decision

### How the socket gets into one container

1. **`mica-node` is a DRA driver, `gateway-socket.sandbox.garam.sh`, whose devices are doors.** It uses Kubernetes' own helper for drivers, `k8s.io/dynamic-resource-allocation/kubeletplugin`. A Pod names a claim template, and one container names the claim in its `resources.claims`. The kubelet asks the driver before the container starts, and containerd mounts what the driver answers in that container and no other. Tried in a namespace at `restricted`, with `hostUsers: false`: two containers got a door each and a third none.
2. **The door is mounted read-only at `/run/sandbox/gateway`.** It holds `gateway.sock`, the proxy; `llm.sock`, the listener for model APIs; and, where the gateway puts a secret in for the door, `ca.pem`, the certificate of the CA it made for it.
   - On the node it is `/run/sluice/doors/<claim uid>/`, below the directory the gateway has already. `doors` is mode 0700 and root's. The node agent makes the sockets 0666: who has the mount may use them, and nobody else reaches them.
   - The node agent sees to every door's directory before it sets a table, since the gateway refuses a whole table for one socket it cannot open.
3. **The kubelet is answered once the gateway has taken the table with the door in it.** Until then the Pod waits, so a container never starts without its socket.
4. **Each node offers a number of doors**, 256 unless the chart says otherwise. The scheduler places a Pod only where one is free, so never on a node without the gateway.

### The name of the policy

5. **The claim names the `EgressPolicy`**, in the parameters it gives the driver: `apiVersion: sandbox.garam.sh/v1alpha1`, `kind: GatewaySocket`, `egressPolicy: <name>`. A field the driver does not know is refused. A claim's spec cannot be changed, so a door keeps its name. A change of the policy itself reaches the door as it reaches a VM.
6. **It is a policy of the claim's own namespace, always.** Who may make Pods and claim templates in a namespace may name each of its policies, as with a VM. The namespace is the wall: those who must not have each other's policies get a namespace each. A name the namespace does not hold opens a door that reaches nothing.
7. **A door is for one container of one Pod.** The node agent reads the Pod and refuses the claim, so the Pod does not start, unless all of this holds:
   - the claim was made from a template for this Pod, and is reserved for it alone;
   - exactly one container names it, init containers counted, and that container names no other door;
   - the Pod is not of a MICA RuntimeClass: a VM has its door already, and a socket of the node does not reach into it.
8. **The API server refuses to reserve a door's claim for a Pod it was not made for.** Without this another Pod of the namespace could name the claim and get the same door, since the kubelet does not ask the driver again for a claim it has prepared. A `ValidatingAdmissionPolicy` on `resourceclaims/status` holds it, for claims given a device of this driver alone. Tried: without the policy the second Pod got the first one's door, with it that Pod stays `Pending`.

9. **Nothing in a Pod picks a socket.** A Pod writes the name of a claim template and nothing of a door: its directory, its id and who it belongs to come from the API server and the node agent. So a wrong or made-up value gives at most a policy of the same namespace, at a door that is the Pod's own and is known by its own uid, for which the broker has no record. The one value that leads to another's door is the name of a claim that exists, `resourceClaimName`, and items 7 and 8 refuse it.
   - An admission policy of whoever runs the namespace can hold its Pods to a form at these places: in the Pod, `spec.resourceClaims[*].resourceClaimTemplateName`, that `resourceClaimName` is not set, and `resources.claims` of each container; in the `ResourceClaimTemplate`, `spec.spec.devices.requests[*].exactly.deviceClassName` and `spec.spec.devices.config[*].opaque.parameters.egressPolicy`.
   - The policy's name is in the template and not in the Pod, and an admission policy sees one object at a time. A template named as its `EgressPolicy` lets the two rules meet. A template's spec cannot be changed either.

### Who asks

10. **The gateway knows the container by the socket a connection came in on**, and by nothing the container says. A box's name is its Pod's uid and its container's name, for the gateway and the broker alike. The node agent reads both from the API server and puts them into the table.
    - A Pod made again under the same name has another uid, so it is another box, and nothing the one before it was given is its own.
    - The table's id is the claim's uid, since an id has 63 characters at most and the two names need more. It stands for one Pod and one container (item 7) and is never used again.
11. **The token request says which container asks** (amending [ADR 0174](./0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) items 2 and 7). `sluice.token.v1.Workspace` gains `container`: `pod_uid` and `name`, which are the box, and `namespace` and `pod`, which help to find it and decide nothing.
    - A request has a `sandbox` or a `container`, never both. A VM's request is as it was.
    - A Pod with no Sandbox gets its policy's connections bound at its doors, which ADR 0174 item 7 refused it. Without a door it gets none, as before.
    - A container has no principal. The broker decides by its own record of the Pod it made, looked up by `pod_uid` and `name`, and refuses a box it has no record of.
12. **Old and new run side by side, and each mix refuses:**

    | | Broker before | Broker after |
    |---|---|---|
    | **Gateway before** | as today | a door's connections get no token; a VM's are as today |
    | **Gateway after** | a request for a container has no Sandbox, so the broker refuses it; a VM's are as today | both are served |

    - The gateway refuses a table with a field it does not know, which would take the VMs' changes with it. So the node agent puts `container` into the table only where the gateway's health names a release that knows it, and until then a claim whose policy has a connection waits.
    - Nothing has to be upgraded in an order.

### When something starts again

13. **No container that runs is left without its door:**

    | What | What happens |
    |---|---|
    | the gateway | The directory stays, so the mounts do. Open connections end. The node agent sees that the gateway has no table, sets it within 5 seconds, and the sockets are there again. No container starts again |
    | the node agent | The gateway keeps its table and serves on. The agent keeps its doors in its state directory and has them in the first table it sets. A Pod that starts meanwhile waits until the kubelet asks again, 46 seconds after the driver was back where it was tried |
    | a container | containerd mounts the same door. Nobody is asked |
    | the Pod | A new Pod is a new claim and a new door. The old door closes when the kubelet gives the claim back, and its id and tokens go with it |
    | the kubelet | It keeps what it prepared, and asks again for what it had not finished. Both answers are the same |
    | the node | `/run` is empty. The node agent makes the directories and the device files again from its state directory. The kubelet starts no container of the Pod before the driver is there. Tried by ending every container and emptying `/run`: the doors were back 74 seconds after k3s was |

### The chart

14. **`gateway.containerSockets.enabled`, false by default.** Off, the chart renders what it rendered before, byte for byte, and no right is added. An installation that runs MICA's computers alone does not need them. It needs the node agent to set the gateway's table; without that the chart refuses it.
15. **What it adds when on:**

    | What | Scope | Why |
    |---|---|---|
    | `DeviceClass`, one | cluster | the name by which a claim asks for a door |
    | `ResourceSlice`, one or more for each node, written by the node agent | cluster | the doors a node has, which the scheduler counts |
    | `ValidatingAdmissionPolicy` and its binding, for claims | cluster | item 8 |
    | `ValidatingAdmissionPolicy` and its binding, for the node agent | cluster | holds each node agent's writes of `ResourceSlice` to its own node and this driver, which RBAC cannot |
    | the node agent: `get` on `resourceclaims` | cluster | the claim it is asked for: its policy, its Pod |
    | the node agent: `get`, `list`, `watch`, `create`, `update`, `patch`, `delete` on `resourceslices` | cluster | to publish its doors |
    | the node agent: the kubelet's `plugins_registry` and its own directory below `plugins` | node | where the kubelet finds a driver |
    | the node agent: `/var/run/cdi` | node | the device files containerd reads |

    - The gateway gets no right, no mount and no user that it has not today. No right on a `Secret` is added.
    - No container becomes privileged, and nothing here needs one that is. The driver is in `mica-node`, which is privileged for its VMs, because the table has one writer.
    - Who makes such Pods needs `create` and `delete` on `resourceclaimtemplates` in its own namespace. The chart gives that to nobody.

garamsh/mica#1558 changes the same part of the chart: it ends `gateway.enabled` and gives the gateway an address by default. Item 14 then only has less to refuse, and what is merged second is fitted to the first.

## What this does not stop

- **The door closes nothing.** The Pod's own network stays. A container has no other way out only where the cluster's network enforces a policy that lets the Pod reach nothing, or where what starts the container forbids it IP sockets, as Adam's wrapper does.
- **Who may make a Pod or run a command in one** in a namespace can use each policy there, and the door of each container it gets into.
- **A container that hands its connection on.** What another process sends through it counts as the container's. Containers that share a process namespace and a user can reach each other's mounts.
- **A door speaks the proxy's protocol.** There is no DNS and no UDP in it, and a program that knows neither a proxy nor a Unix socket cannot use it.
- **Who uses up the doors of a node** keeps other Pods from being placed there. A `ResourceQuota` can bound the devices of a class in a namespace.
- **Who holds a node's root, or may delete the cluster's admission policies**, is past all of this.
- **A node where SELinux enforces** is not tried. Whether its policy lets a container connect to the gateway's socket is not known.

## What sluice lacks

Only item 11: `container` in a workspace of the table and in the token request, and a release with it. Its sockets, rules, records and CAs for each workspace are there. Its broker drops tokens by the workspace's id, which stays.

## How it is built

Each is one pull request.

| | Where | What | What shows it |
|---|---|---|---|
| 1 | mica | the driver, the doors in the table with hosts, the chart's part and both admission policies, off by default | the cluster test below; the chart's bytes with it off are those before |
| 2 | sluice | `container` in the table and in the token request; a release | the broker's conformance test; a request with both identities is refused; a broker from before refuses |
| 3 | mica | the pin; `container`, connections and model APIs of a door, `ca.pem` | the cluster test with a broker of its own: it is told the right container, and nothing a container sends changes that; each mix of item 12 |

**The cluster test comes first.** It is part of the job `kubernetes`, in a namespace at `restricted`, with a policy that lets the Pods reach nothing:

- in one Pod two containers with a door each reach their own host and are refused the other's, by the socket and by the network, and a third container has no socket;
- a second Pod that names the first one's claim does not start, and neither does one of a MICA RuntimeClass, one whose claim two containers name, or one that names another namespace's policy as if it were there;
- the gateway, the node agent, a container and the kubelet are each started again, and `/run` is emptied as by a reboot: each door works again, and no container but the one that was ended has started again;
- a Pod without a door and a Sandbox work as before.

`make test-kubernetes` runs without a gateway today, so the first pull request turns one on there.

## Consequences

- A Pod with doors names a claim template for each, and whoever makes the Pod makes and deletes those too.
- A Pod cannot start on a node whose node agent or gateway is away, and starts up to a minute or so after they are back. One that runs goes on.
- The node agent follows one more interface of the kubelet.

## Signs the decision was wrong

- Pods wait on claims for longer than the gateway or the node agent is away.
- A container is found with another's door.
- A release of Kubernetes changes what the kubelet does with a prepared claim, and item 8 no longer holds it.
- Nodes run out of doors while they have room for Pods.

## Alternatives rejected

- **An ephemeral CSI volume.** It is the plainer interface: the Pod names the policy in the volume, no other Pod can name that volume, and neither item 8 nor a claim template would be needed. But a driver has to mount into the kubelet's directory so that the node sees it, and Kubernetes allows `mountPropagation: Bidirectional` to privileged containers alone. A driver that leaves out the mount relies on what the kubelet does not promise. It is the way to take if DRA proves wrong, since `mica-node` is privileged today for another reason.
- **The SPIFFE CSI driver as it is** (`spiffe/spiffe-csi`), which mounts a directory with a socket into Pods. It is widely used and complete, but it is privileged too, and gives every Pod the same directory. The gateway would have to find the container from the process at the other end of the socket.
- **A plugin of containerd (NRI)** that adds the mount as a container is made. It needs no object in the cluster and knows the container by name. But a container made while the plugin is away starts without its socket and stays so, and the plugin stands in the way of every container of the node.
- **A device plugin.** The kubelet does not tell it which Pod or container it answers.
- **The node agent puts the socket into an `emptyDir` of the Pod.** It relies on where the kubelet keeps such a volume, the container starts before the socket is there, and every container that mounts it can write in it.
- **The policy's name in an annotation of the Pod**, as for a VM. An annotation can be changed while the Pod runs, and would have to name containers in a form of its own.
- **The container told to the broker by the id alone.** The broker would have to read claims to know whose it is.
