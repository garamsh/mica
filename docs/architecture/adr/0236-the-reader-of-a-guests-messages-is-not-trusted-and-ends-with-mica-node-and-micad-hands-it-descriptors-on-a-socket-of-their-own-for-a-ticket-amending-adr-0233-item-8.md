# ADR 0236: The reader of a guest's messages is not trusted and ends with mica-node, and micad hands it descriptors on a socket of their own for a ticket, amending ADR 0233 item 8

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md) item 8 has a process for each computer read what its drivers send, so that a guest that breaks into it reaches no other computer. It does not say what `mica-node` may believe of that process, or when the process ends.
- The same item hands over a connection and a memory descriptor "through the runtime API". That API is gRPC, which carries no descriptor.
- A pool a client was given cannot be taken back: it is sealed, and stays in memory until the client closes it.

## Decision

The rules are in [device-driver.md](../device-driver.md) §Who reads the guest's messages; this records what was chosen.

1. **`mica-node` checks what the process gives it**, as the process checks what the guest gives: the length and the numbers of a message, and the seals and the size of a pool.
2. **The process ends when its connection to `mica-node` ends.** The drivers' own watchdog then makes the devices neutral.
3. **The process has a memory limit**, which its pools count against. Past it that computer's devices go down and no other's. A pool counts against its caller until the session ends also when it was closed, and a caller gets only so many new ones in a minute (CC-42).
4. **A descriptor is authorized by the runtime API and handed over beside it.** The call answers a ticket that is random, good once and for a short time, and bound to one run of the Machine and one port, and `micad` gives the descriptor on a second Unix socket to whoever brings the ticket. This amends ADR 0233 item 8; that `micad` reads nothing a driver sends stands.

## Consequences

- The rights to a Machine are checked in one place, the runtime API, and the second socket knows only tickets.
- `micad` has one more socket, and keeps the tickets it gave until they are used or too old. A restart of `micad` ends them, and the client asks again.
- A fault of `mica-node` lets go of what clients held in every computer of the node.
- **What stays open: the H.264.** `mica-node` cannot check it without decoding it, so a guest that broke into the process can send hostile bytes to the decoder of a client. A client that must not rely on the process takes the pictures on the host instead, whose numbers and memory are checked.
- **What stays open: memory of ended sessions.** Clients on the same host that open sessions again and again and keep every descriptor reach the memory limit in the end. That computer's devices then go down, and its screen for a person too; the halt does not need them.
- Each frame costs `mica-node` a check of its numbers, and none of its pixels.

## Signs the decision was wrong

- Clients close pools so late that a computer in ordinary use meets the memory limit.
- Tickets run out between the two calls on a busy node, and the time for them is raised again and again.

## Options considered

- **The descriptor over the runtime API's own socket.** gRPC owns that connection's bytes, and a message with a descriptor cannot be put among them.
- **A second socket that is asked by the Machine's name.** It would need the checks of the runtime API a second time.
- **`micad` listens on a socket for each device in the Machine's directory.** Whoever reaches the file has the device, there is a file to remove for each, and a memory descriptor would need the same second protocol.
- **`micad` starts the process and gives it the descriptors.** `micad` would then know of drivers, which ADR 0233 keeps out of it.
- **The process goes on without `mica-node` and is found again.** A device would stay held for a client nobody can reach.
