# ADR 0261: A container of a Pod that is not a VM gets its gateway socket through an ephemeral CSI volume that names its EgressPolicy, amending ADR 0174 items 2 and 7

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Decided for garamsh/mica#1572. Not built.

## Context

- [ADR 0219](./0219-sluice-is-a-part-of-mica-installed-with-it-and-the-door-of-each-box-we-close-not-a-layer-under-everything-amending-adr-0081-item-2-adr-0151-items-2-and-7-and-adr-0173-items-2-and-3.md) item 5 gives each plugin container of a body the gateway of its node, sluice, through a Unix socket mounted in it alone. How the socket gets there was left open.
- The containers of a Pod share one address, so the gateway cannot tell them apart by it. The namespace is at the Pod Security level `restricted`, which refuses `hostPath`.
- sluice already serves this: a workspace of its table may be known by its sockets, with rules, secrets and records of its own (garamsh/sluice at `dca580c5ad3c0253c92b81d16e30417d037c5f19`, `docs/architecture/egress.md`). The node agent, `mica-node`, writes that table whole and is its one writer ([ADR 0173](./0173-a-node-sends-a-workspaces-tcp-80-and-443-and-port-53-to-the-egress-gateway-and-drops-its-other-udp-icmp-and-ipv6-and-the-node-agent-gives-the-gateway-each-vm-with-the-hosts-of-the-egresspolicy-its-pod-names.md) item 6).
- Kubernetes has two ways for a node's program to give a Pod something of its own: a CSI driver, which mounts a volume, and Dynamic Resource Allocation (DRA).
- Both were tried in CI, on a node made for it (k3s v1.36.8+k3s1, containerd 2.3.8), with a small driver that listens in the gateway's place. The programs are on the branch `spike/1572-container-socket`: CSI at `6ac970860c76a66d8956333d9719169092d2fbe3`, run 53063908552 on 2027-01-01; DRA at `ff9fd9f99de49750410c9233fa17e3bf644eeaf2`, runs 53054832757 and 53055806411 on 2026-12-31. "Tried" below means the first. sluice and `mica-node` were not part of either.

A *door* below is one container's directory with its sockets.

## Decision

### How the socket gets into one container

1. **`mica-node` is a CSI driver, `gateway-socket.sandbox.garam.sh`, for ephemeral volumes alone.** A Pod names the volume in its own spec, and one container mounts it:

   ```yaml
   volumes:
     - name: gateway
       csi:
         driver: gateway-socket.sandbox.garam.sh
         readOnly: true
         volumeAttributes: {egressPolicy: <name>}
   ```

   The kubelet asks the driver before any container of the Pod starts, and the driver mounts the door for it. Tried with `hostUsers: false`: two containers got a door each and a third none.
   - The `CSIDriver` object has `podInfoOnMount: true`, so the kubelet says which Pod it asks for; `volumeLifecycleModes: [Ephemeral]`, so no PersistentVolume can name the driver; `attachRequired: false`; `fsGroupPolicy: None`, so the kubelet changes no owner in a door.
   - **A namespace at `restricted` allows the volume with nothing added**, which was tried too. Kubernetes' own check lets every inline `csi` volume pass. The label `security.openshift.io/csi-ephemeral-volume-profile` is OpenShift's own and not Kubernetes'. The chart does not set it: MICA was not tried there.
2. **The door is mounted read-only, by convention at `/run/sandbox/gateway`.** The Pod writes the path. The door holds `gateway.sock`, the proxy; `llm.sock`, the listener for model APIs; and, where the gateway puts a secret in for the door, `ca.pem`, the certificate of the CA it made for it.
   - On the node it is `/run/sluice/doors/<id>/`, below the directory the gateway has already. `doors` is mode 0700 and root's. The node agent makes the sockets 0666: who has the mount may use them, and nobody else reaches them.
   - The node agent sees to every door's directory before it sets a table, since the gateway refuses a whole table for one socket it cannot open.
3. **The kubelet is answered once the gateway has taken the table with the door in it.** Until then the Pod waits, so a container never starts without its socket.
4. **The scheduler knows nothing of doors.** A Pod on a node without the driver waits there, so whoever makes the Pod gives it a `nodeSelector` where only some nodes have MICA.

### The name of the policy

5. **The volume names the `EgressPolicy`, and nothing else.** An attribute the driver does not know is refused. A Pod's volumes cannot be changed, so a door keeps its name. A change of the policy itself reaches the door as it reaches a VM.
6. **It is a policy of the Pod's own namespace, always.** Who may make Pods in a namespace may name each of its policies, as with a VM. The namespace is the wall: those who must not have each other's policies get a namespace each. A name the namespace does not hold opens a door that reaches nothing.
7. **A door is for one container of one Pod.** The kubelet names the Pod and the volume and not the container. The node agent reads the Pod from the API server, takes the name of the container that mounts the volume, and refuses the volume, so the Pod does not start, unless all of this holds:
   - the Pod has the uid the kubelet named, and is on this node;
   - exactly one container mounts the volume, init containers counted, once and whole, without `subPath`, which would keep the old socket when the gateway makes a new one;
   - that container mounts no other door;
   - the volume is `readOnly: true`, so that not even root in the container can put something else in the socket's place;
   - the Pod is not of a MICA RuntimeClass: a VM has its door already, and a socket of the node does not reach into it.

   Two containers on one volume, a volume that is not read-only, `subPath` and an unknown attribute were tried: no container of these Pods ran, and the Pod's events say why.
8. **No Pod can name another's door.** An ephemeral volume is part of its Pod and has no name outside it, so this needs no admission policy that could be missing.
9. **Nothing in a Pod picks a socket.** A Pod writes the name of a policy and where the door is mounted. The door's directory, its id and who it belongs to come from the API server and the node agent. So a made-up value gives at most a policy of the same namespace, at a door that is the Pod's own and is known by its own uid, for which the broker has no record.
   - An admission policy of whoever runs the namespace sees all of it in one object, the Pod: `spec.volumes[*].csi.driver`, `.readOnly` and `.volumeAttributes.egressPolicy`, and the `volumeMounts` of `spec.containers[*]` and `spec.initContainers[*]`.

### Who asks

10. **The gateway knows the container by the socket a connection came in on**, and by nothing the container says. A box's name is its Pod's uid and its container's name, for the gateway and the broker alike. The node agent reads both from the API server and puts them into the table.
    - A Pod made again under the same name has another uid, so it is another box, and nothing the one before it was given is its own.
    - The table's id is `c-` and the first 40 hex digits of the SHA-256 of the two, since an id has 63 characters at most and the two names need more. It names the door's directory too, and is never used again.
11. **The token request says which container asks** (amending [ADR 0174](./0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) items 2 and 7). `sluice.token.v1.Workspace` gains `container`: `pod_uid` and `name`, which are the box, and `namespace` and `pod`, which help to find it and decide nothing.
    - A request has a `sandbox` or a `container`, never both. A VM's request is as it was.
    - A Pod with no Sandbox gets its policy's connections bound at its doors, which ADR 0174 item 7 refused it. Without a door it gets none, as before.
    - A container has no principal. The broker decides by its own record of the Pod it made, looked up by `pod_uid` and `name`, and refuses a box it has no record of.
12. **Old and new run side by side, and each mix refuses:**

    | | Broker before | Broker after |
    |---|---|---|
    | **Gateway before** | as today | a door's connections get no token; a VM's are as today |
    | **Gateway after** | a request for a container has no Sandbox, so the broker refuses it; a VM's are as today | both are served |

    - The gateway refuses a table with a field it does not know, which would take the VMs' changes with it. So the node agent puts `container` into the table only where the gateway's health names a release that knows it, and until then a Pod whose door's policy has a connection waits.
    - Nothing has to be upgraded in an order.

### When something starts again

13. **No container that runs is left without its door:**

    | What | What happens |
    |---|---|
    | the gateway | The directory stays, so the mounts do. Open connections end. The node agent sees that the gateway has no table, sets it within 5 seconds, and the sockets are there again. No container starts again |
    | the node agent | The gateway keeps its table and serves on. The mounts are the node's, so they stay. The agent keeps its doors in its state directory and has them in the first table it sets. A Pod that starts or ends meanwhile waits until the kubelet asks again: tried, a new Pod had its door 17 seconds after the driver was back |
    | a container | It gets the same mount. The driver is not asked. Tried |
    | the Pod | A new Pod is another box with a door of its own. The old door closes when the kubelet gives the volume back, and its id and tokens go with it. Tried |
    | the kubelet | It finds the volumes in the Pods' directories and may ask for them again. The agent looks at what is mounted and mounts nothing twice. Tried |
    | the node | `/run` and the mounts are gone. The node agent makes the directories again from its state directory, and the kubelet asks for each volume before it starts a container of the Pod. Tried by ending every container, unmounting and emptying the driver's part of `/run`: both doors were back at the first look, after k3s was ready |

    **A mount that could not be removed holds no socket.** The agent takes the door out of the gateway's table and removes its directory first, and unmounts then. If that fails it tells the kubelet so, which asks again, and the Pod stays `Terminating` until it is done. At its start and on each pass the agent also takes away each door whose Pod the API server no longer has. Tried: a Pod was deleted by force while the driver was away and the kubelet was started again; its two mounts stayed, and were gone 6 seconds after the driver was back, as the kubelet asked again. The agent's own look was not part of it. An unmount that itself fails was not tried.

### The chart

14. **`gateway.containerSockets.enabled`, false by default.** Off, the chart renders what it rendered before, byte for byte, and no right is added. An installation that runs MICA's computers alone does not need them. It needs the node agent to set the gateway's table; without that the chart refuses it.
15. **What it adds when on:**

    | What | Scope | Why |
    |---|---|---|
    | `CSIDriver`, one | cluster | what the kubelet tells the driver, and which volumes it is for |
    | `mica-node`: the kubelet's `pods` directory, with `mountPropagation: Bidirectional` | node | where the kubelet wants the volume |
    | `mica-node`: its own directory below the kubelet's `plugins` | node | the driver's socket |
    | a container `csi-node-driver-registrar` in the Pod of `mica-node`, with that directory and `plugins_registry` | node | Kubernetes' own program that tells the kubelet of a driver; not privileged, without capabilities |

    - **No right at the API server is added.** The node agent may `get` Pods already. The gateway gets no right, no mount and no user that it has not today.
    - **No new container is privileged.** Kubernetes allows `Bidirectional` to privileged containers alone, and `mica-node` is one already, for its VMs.
    - **What the new mount adds to `mica-node`:** it sees the volumes of every Pod of the node today, `Secret`s among them, through `/host`, which is read-only. With the new mount it can also write in them, and what it mounts there appears on the node and stays when its container ends. A privileged container could reach both before by other means, so this widens what a mistake of its own can do and not what someone who has taken it over can. It writes only below `volumes/kubernetes.io~csi/` of a Pod the kubelet asks it for, at a path it has checked against the Pod's uid.
    - Who makes such Pods needs no right but to make Pods.

garamsh/mica#1558 changes the same part of the chart: it ends `gateway.enabled` and gives the gateway an address by default. Item 14 then only has less to refuse, and what is merged second is fitted to the first.

## What this does not stop

- **The door closes nothing.** The Pod's own network stays. A container has no other way out only where the cluster's network enforces a policy that lets the Pod reach nothing, or where what starts the container forbids it IP sockets, as Adam's wrapper does.
- **Who may make a Pod or run a command in one** in a namespace can use each policy there, and the door of each container it gets into.
- **A container that hands its connection on.** What another process sends through it counts as the container's. Containers that share a process namespace and a user can reach each other's mounts.
- **An ephemeral container added to a running Pod** can mount a door's volume, and is then taken for the door's own container. Tried: the driver is not asked, so MICA cannot refuse it. It needs the right to `pods/ephemeralcontainers`, which like `pods/exec` lets its holder act in the Pod. It can be seen in the Pod's `spec.ephemeralContainers[*].volumeMounts` and in the API server's audit log, and an admission policy of the namespace can refuse it there.
- **A door speaks the proxy's protocol.** There is no DNS and no UDP in it, and a program that knows neither a proxy nor a Unix socket cannot use it.
- **Who holds a node's root** is past all of this.
- **A node where SELinux enforces** is not tried. Whether its policy lets a container connect to the gateway's socket is not known.

## What sluice lacks

Only item 11: `container` in a workspace of the table and in the token request, and a release with it. Its sockets, rules, records and CAs for each workspace are there. Its broker drops tokens by the workspace's id, which stays.

## How it is built

Each is one pull request.

| | Where | What | What shows it |
|---|---|---|---|
| 1 | mica | the driver, the doors in the table with hosts, the chart's part, off by default | the cluster test below; the chart's bytes with it off are those before |
| 2 | sluice | `container` in the table and in the token request; a release | the broker's conformance test; a request with both identities is refused; a broker from before refuses |
| 3 | mica | the pin; `container`, connections and model APIs of a door, `ca.pem` | the cluster test with a broker of its own: it is told the right container, and nothing a container sends changes that; each mix of item 12 |

**The cluster test comes first.** It is part of the job `kubernetes`, in a namespace at `restricted`, with a policy that lets the Pods reach nothing:

- in one Pod two containers with a door each reach their own host and are refused the other's, by the socket and by the network, and a third container has no socket;
- a second Pod with the same spec gets a door of its own; a Pod of a MICA RuntimeClass does not start, nor does one whose volume two containers mount, is not read-only or has another attribute; one that names another namespace's policy reaches nothing;
- the gateway, the node agent, a container and the kubelet are each started again, and `/run` is emptied as by a reboot: each door works again, and no container but the one that was ended has started again; a Pod deleted while the node agent is away leaves no door and no mount once it is back;
- a Pod without a door and a Sandbox work as before.

`make test-kubernetes` runs without a gateway today, so the first pull request turns one on there.

## Consequences

- Whoever makes a Pod writes its doors in the Pod, and has nothing else to make or delete.
- A Pod cannot start on a node whose node agent or gateway is away, nor end on one whose node agent is. One that runs goes on. So Pods with doors are deleted before `gateway.containerSockets.enabled` is turned off or MICA is removed.
- The node agent follows one more interface of the kubelet, CSI, which is stable, and the chart pins one more image.

## Signs the decision was wrong

- **`mica-node` no longer has to be privileged for its VMs.** The door would then be the one reason left, and this decision is to be looked at again, DRA first.
- Pods wait on their volumes, or stay `Terminating`, for longer than the gateway or the node agent is away.
- A container is found with another's door.
- Mounts below the kubelet's directory are found whose Pod is gone.

## Alternatives rejected

- **Dynamic Resource Allocation.** A container names a resource claim, the claim names the policy, and containerd mounts the door. It works, and its driver needs no privilege: tried, two containers got a door each and a third none, writing was refused, and the doors were back after the driver, a container, k3s and, by ending every container and emptying `/run`, the node were started again, a waiting Pod 46 seconds after the driver and the emptied node 74 seconds after k3s. It was rejected for this:
  - another Pod of the namespace can name the claim. Tried: it got the same door, and was kept out only by a `ValidatingAdmissionPolicy`. Where that is missing or deleted, the door is open;
  - the policy's name is in a claim template and not in the Pod, so an admission policy of the namespace has to hold two objects together, and whoever makes the Pod makes and deletes templates and needs the right to;
  - it puts more into the cluster: a `DeviceClass`, `ResourceSlice`s for each node, a number of doors to choose, two admission policies, and rights for the node agent on claims and slices.

  What it saves, a privileged driver, saves nothing while `mica-node` is privileged.
- **The SPIFFE CSI driver as it is** (`spiffe/spiffe-csi`), which mounts a directory with a socket into Pods. It is widely used and complete, but it gives every Pod the same directory. The gateway would have to find the container from the process at the other end of the socket.
- **A plugin of containerd (NRI)** that adds the mount as a container is made. It needs no object in the cluster and knows the container by name. But a container made while the plugin is away starts without its socket and stays so, and the plugin stands in the way of every container of the node.
- **A device plugin.** The kubelet does not tell it which Pod or container it answers.
- **The node agent puts the socket into an `emptyDir` of the Pod.** It relies on where the kubelet keeps such a volume, the container starts before the socket is there, and every container that mounts it can write in it.
- **The policy's name in an annotation of the Pod**, as for a VM. An annotation can be changed while the Pod runs, and would have to name containers in a form of its own.
- **The container told to the broker by the id alone.** It is a hash, so the broker would have to make it itself to know whose it is.
