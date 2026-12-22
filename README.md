# MICA

MICA (Modular Isolated Computer Architecture) runs isolated computers. Each one is a virtual machine with its own kernel, a root file system made from a container image, a terminal and files. The base is general purpose, and you add to it what the work needs, such as a language, Docker or a screen.

MICA runs on one Linux host, or on a Kubernetes cluster you run.

The target of MICA v0.4.0 is a computer that a person, a program or an agent can ask what it offers, and use its commands, files and chosen devices (screen, pointer, keyboard, sound) through one contract, on a cluster or on one host. It is accepted and not built: [docs/architecture/target.md](./docs/architecture/target.md).

## What works today

- **An isolated computer from a container image.** Each runs in a virtual machine of its own, on Firecracker or Cloud Hypervisor. It can be started, stopped, paused, saved to disk with its memory and restored on the same node.
- **A terminal, commands and files.** A guest agent in each computer serves them, and on a cluster the node API passes them to a caller with the right to use them.
- **Plugins.** A plugin is a read-only layer added to a computer that runs: Node.js, Python, Go, Rust, Docker, a git hook, coding agents, or a screen served over VNC. `mica plugin build` makes one from a devcontainer Feature.
- **A network with rules.** The node holds each computer to its network policy. On a cluster a gateway can also put in the key of a model or an API, so the key is never inside the computer.
- **A cluster install.** A Helm chart gives a cluster two RuntimeClasses, `mica-light` and `mica-computer`, and each computer is an agent-sandbox `Sandbox` of one of them.

## What does not work yet

- No graphics card and no emulator can be added on a cluster.
- A volume claim of a Pod is not mounted in its computer: files are kept in the computer's own disk.
- A saved computer is restored only on the node that saved it, by the same version of its virtual machine monitor and on the same CPU model.
- On one host there is no command that makes a computer. A program does it through the runtime API's Go client, `lib/runtimeapi/`.

## The programs

| Program | What it does |
|---|---|
| `micad` | the daemon of a node: runs the virtual machines and serves the runtime API |
| `mica` | the operator's command: checks a host, writes the daemon's configuration, checks a cluster's upgrade and builds plugins |
| `mica-node` | the node agent of a cluster: runs each Pod of a MICA RuntimeClass as a virtual machine on `micad`, and serves the node API |
| `containerd-shim-mica-v2` | the containerd shim that passes a Pod to the node agent |
| `mica-controller` | the cluster's controller and admission webhooks |

## Where to read

- `docs/operations/README.md`: installing, upgrading and recovering MICA, and moving to it from v0.1.x, which had other names
- `docs/architecture/README.md`: the index of the architecture documents and decisions
- `docs/architecture/structure.md`: the shape, the folders and what each holds
- `docs/convention/README.md`: the conventions every change follows
- `AGENTS.md`: who may change what
