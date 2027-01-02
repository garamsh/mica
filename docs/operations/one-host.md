# One host without Kubernetes

How to run computers from `Sandbox` objects on a host that is no Kubernetes node: starting `mica-host`, asking it for a computer, giving a client a socket to it, and what a restart leaves. Why it works as it does is in [ADR 0265](../architecture/adr/0265-one-host-is-served-by-mica-host-a-program-beside-micad-that-shares-the-node-agents-code-keeps-each-sandbox-in-a-file-and-gives-each-client-a-socket-of-its-own-adding-to-adr-0216-and-adr-0213-item-12.md).

It is being built ([#1591](https://github.com/garamsh/mica/issues/1591)). It is not part of MICA v0.5.0; v0.5.1 brings it. Today a computer is made, listed, inspected and deleted, and serves the Computer contract on client sockets, with sessions and processes. It sleeps on the disk while its `operatingMode` is `Suspended`. It has no devices and no way out to a network, and no package holds `mica-host` yet.

## What it needs

- **A running micad** for each kind of VM the host is to run ([install.md](./install.md)). `mica-host` is its only client: a micad that a node agent uses cannot be shared, since each renews the other's fencing deadline.
- **`mica-host`**, built from a checkout with `cd host && CGO_ENABLED=0 go build -o /usr/local/bin/mica-host ./cmd/mica-host`.
- **The right to open micad's socket**, which root has.

## The configuration

`/etc/mica/host.json`, or the file that `--config` names. `mica-host` reads it when it starts, and refuses a field it does not know.

```json
{
  "runtimes": {
    "mica-computer": "/run/mica/micad.sock"
  },
  "trust_policy": {
    "requireSignature": false
  }
}
```

| Field | What it is | Without it |
|---|---|---|
| `runtimes` | the socket of each micad, by the `runtimeClassName` that names it | refused, and so is a file that lacks the one a kept Sandbox names |
| `socket.path` | the administration socket | `/run/mica-host/host.sock` |
| `socket.mode` | its permissions in octal | `0600` |
| `socket_dir` | where the client sockets are served, a directory for `mica-host` alone: one that holds something else is refused | `/run/mica-host/clients` |
| `state_dir` | where the Sandboxes and the client sockets are kept; only `mica-host`'s user reads it | `/var/lib/mica-host` |
| `trust_policy` | the signers of images, as the `spec` of a `TrustPolicy` has them ([cluster-install.md](./cluster-install.md)) | no signature is required |

Whoever opens the administration socket may make and delete every computer of the host. Give it to another user only where that user may do so.

With `requireSignature`, an image names its registry as well as its digest, and a Sandbox is refused while a registry does not answer.

A kept computer follows the trust policy of now. Its images are checked when `mica-host` starts and before each start of its VM. One that the policy refuses does not run: its VM is stopped, its disk is kept, and its condition `Ready` names each image and why. It runs again on its disk once the policy allows it. While a registry does not answer, or no longer has the image, a VM that runs runs on, and nothing else of the computer is started.

## Making a computer

```json
{
  "apiVersion": "agents.x-k8s.io/v1beta1",
  "kind": "Sandbox",
  "spec": {
    "podTemplate": {
      "spec": {
        "runtimeClassName": "mica-computer",
        "containers": [
          {
            "name": "computer",
            "image": "registry.example/computer@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
            "resources": { "limits": { "cpu": "2", "memory": "4Gi" } }
          }
        ]
      }
    }
  }
}
```

```sh
host() { curl --silent --unix-socket /run/mica-host/host.sock "$@"; }
sandbox=http://mica/v1alpha1/namespaces/default/sandboxes/first

host --request PUT --data @sandbox.json "$sandbox"
host "$sandbox"
host http://mica/v1alpha1/sandboxes
host --request DELETE "$sandbox"
```

- The `PUT` answers once the Sandbox is kept. The computer runs when its condition `Ready` is `True`. Until then the condition's message says what is done or what stands in the way, and `mica-host` tries again by itself.
- A Sandbox with a field that one host cannot serve is refused whole, with each such field and what to write in its place, and nothing is made. Claims, Secrets, Services, service accounts, templates and the kubelet's probes are among them.
- A second `PUT` changes the `operatingMode`, the labels and the annotations alone. For any other change, delete the computer and make another.
- The `sizeLimit` of an `emptyDir` with the medium `Memory` is its size. That of one on the disk is added to the size of the computer's disk, and nothing stops the volume at it.
- The `DELETE` answers when the delete has begun. The computer and its disk are gone when a `GET` answers 404.

The calls and their problems are listed in `lib/hostapi`.

## Putting a computer to sleep

`PUT` the Sandbox again with `"operatingMode": "Suspended"` in its `spec`. The computer's memory is written to the host's disk beside its own disk and given back, and nothing wakes the computer: a call on a client socket is refused with 409, and `Acquire` as `ASLEEP`. With `"operatingMode": "Running"` it goes on where it was, its programs still running.

- The condition `Suspended` is `True` once the memory is given back. While it is `False`, the computer is held paused in memory, its message says what stands in the way, and `mica-host` tries again. A computer that an earlier release's VMM runs stays so until it is `Running` again and its VM has ended.
- A computer that is not running yet, or whose VM ended, is not started while it is `Suspended`.
- The trust policy is asked before a computer is woken, as before a start. One that it refuses sleeps on.
- A `DELETE` ends a `Suspended` computer as it sleeps: its containers are not told to end.

## Giving a client a socket

A client uses a computer on a socket of its own, which opens the computers and the roles that it names and nothing else. The socket is the client's credential: whoever can open it is the caller, and there is no token. Two clients that are to be told apart get two sockets.

```json
{
  "computers": [{ "namespace": "default", "name": "first" }],
  "roles": ["agent"],
  "user": 1000
}
```

```sh
socket=http://mica/v1alpha1/sockets/helper

host --request PUT --data @socket.json "$socket"
host http://mica/v1alpha1/sockets
host --request DELETE "$socket"
```

The answer's `path` is where the socket is, `/run/mica-host/clients/helper/computer.sock`. Without `user` only `mica-host`'s own user opens it, and a `group` lets its members open it too. A box that is to use the computer is given the directory and not the socket, since a restart makes the socket anew in it.

On the socket each computer serves the Computer contract ([computer.md](../architecture/computer.md)) below `/v1/namespaces/<namespace>/sandboxes/<name>`, over HTTP without TLS:

```sh
curl --silent --unix-socket /run/mica-host/clients/helper/computer.sock \
  http://computer/v1/namespaces/default/sandboxes/first/describe/v1beta1
```

- **A computer that the socket does not name** is refused with 403, made or not. One may be named before it is made.
- **`roles`** are those a session may take, `agent`, `person` or both. With none the socket opens no device and no process, and the base calls still run commands in the computer.
- **A second `PUT`** changes what the socket opens. A session that lost its computer or its role ends at its next renewal, which is within a minute. A change of the user or the group ends the connections there are, and so does a `DELETE`.

## What a restart leaves

| What ended | What becomes of the computers |
|---|---|
| `mica-host` | they run on, and the next `mica-host` takes them up. A delete that had begun is finished. The client sockets are served again at the same paths, and a client opens its session anew |
| a computer's VM | it starts again on its disk, and its containers on what they wrote. An `emptyDir` with the medium `Memory` is empty then, and an init container that had ended does not run again to fill it |
| a container | it starts again as the Pod's `restartPolicy` says, as a new container: what it wrote outside a volume is gone, as on a cluster |
| the host | each computer starts again on its disk once micad and `mica-host` run. A `Suspended` one sleeps on, and goes on where it was once it is `Running` |

A VM that no Sandbox names is left as it is, and named in the log at each start. The other way round, a Sandbox whose VM micad no longer has gets no other, since its disk would be empty: its condition `Ready` says so, and it is yours to delete and make again.

One `mica-host` runs on a state directory; a second one ends with an error.
