# ADR 0246: The program that reads a computer's guest is a process of mica-node's that the kernel holds in an empty root, empty namespaces, a memory limit and a list of system calls

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md) item 8 has a process for each computer, with the least rights, read what its drivers send. [ADR 0236](./0236-the-reader-of-a-guests-messages-is-not-trusted-and-ends-with-mica-node-and-micad-hands-it-descriptors-on-a-socket-of-their-own-for-a-ticket-amending-adr-0233-item-8.md) has it end with `mica-node` and gives it a memory limit. Neither says what enforces that.
- `mica-node` is root in a privileged container on the host's network and PID namespace. It holds the node's credentials and descriptors of every computer.
- A guest that breaks into the process runs its own code there. Whatever the program would do by itself, such as to end when a connection closes, does not hold then.
- Not every kernel MICA runs on confines an `AF_VSOCK` socket to a network namespace, and through one a process reaches the ports of every guest on the host.

## Decision

1. **The reader is a program of its own, not `mica-node` started again.** It is linked statically and is the only file in its directory.
2. **What `mica-node` asks of the kernel at the start**: that directory as the process's root; a network, a PID, an IPC and a UTS namespace of its own; a user that is not root and has no groups; a cgroup with `memory.max`, no swap and a bound on its threads; and SIGKILL when `mica-node` ends (`PR_SET_PDEATHSIG`). Of `mica-node`'s descriptors it gets one, its connection.
3. **What the program asks of the kernel before it reads anything**: no core file, a bound on its descriptors, and a filter that ends it at every system call that is not on a list. The list is what the Go runtime needs, and reading, writing and mapping what the process was handed. It has no call that opens a file, makes a socket, starts a program, reaches another process, maps memory as code, takes huge pages, which the memory limit does not count, or takes back what the start gave.
4. **Without a memory limit there is no process.** `mica-node` keeps the processes' cgroups in one directory, and when it starts it ends what is left there.
5. **Each of these has a test that tries to break it** with a program that stands in for one a guest took over, and a control that does the same without what holds it.

## Consequences

- Two independent things stand between a guest that took the process over and a file or a network: the list, and the empty root and namespaces.
- `mica-node` needs write access to one directory of the cgroup hierarchy.
- A Go release whose runtime makes another system call ends the program at its start or under load, and the tests show it. The list is then extended by hand.
- A device reader costs a process and its Go runtime for each computer whose devices are on.

## Signs the decision was wrong

- The list grows at each Go release, or the program ends in the field for a call the tests did not make.
- The memory of the processes counts on a node with many computers.

## Options considered

- **Start `mica-node` itself again with another argument.** No second file to ship; but the process would carry all of its code, and its root would have to hold it.
- **A user namespace.** Nodes turn it off, Talos by default, and `mica-node` is root already.
- **Landlock in place of the empty root.** It needs a kernel's version and still leaves names to find; the VMM's confinement uses it since a VMM opens files ([ADR 0015](./0015-the-supervisor-confines-every-vmm-process-the-same-way.md)), and this program opens none.
- **A filter that refuses with an error in place of ending the process.** A program that was taken over could go on trying.
- **Rust or C, for a shorter list of calls.** A second toolchain in `host/`, and the messages' types exist in Go there.
