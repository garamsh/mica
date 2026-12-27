# ADR 0233: The Driver contract's v1alpha1 is one program for each device on a vsock port with a stop connection of its own, declared under `drivers` in the plugin's config

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- [ADR 0214](./0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md) makes a driver a plugin that declares its devices and serves a stream. Step 1 ([#1371](https://github.com/garamsh/mica/issues/1371)) defines the declaration and the stream.
- A plugin's config today has `services`, which the Guest Agent runs while the plugin is on and does not start again, and nothing that says a service is a driver ([evidence/drivers.md](../evidence/drivers.md) section 9).
- The device has to go neutral with the client, the host's program and the network dead, and a wake resets every vsock connection.

## Decision

The rules are in [device-driver.md](../device-driver.md); this records what was chosen.

1. **A plugin's config declares its devices under `drivers`**: kind, contract version, service, vsock port, a schema of settings, and the slots of its shared memory, whose size the plugin's author knows and the host has to have before the driver runs. The type and schema are in `lib/computerapi/`; #1372 adds the field to `lib/plugin/`.
2. **One device is one program on one vsock port**, and the host connects to it.
3. **The host opens two connections, one for actions and one for stop.** They are a pair with one number, and a driver acts only while it has both. Each message is a length and protobuf, as on the Computer contract's Unix socket.
4. **Every action carries an epoch, and only a stop changes it.** An action of an earlier epoch is not done, whichever connection is read first.
5. **The driver keeps the watchdog.** It declares how long it goes on without a message from the host, goes neutral by itself, and is armed again only by a stop with a new epoch.
6. **A device's messages are the Computer contract's**, in pixels of the monitor and without the client's names. The host converts and checks before it sends.
7. **Frames are whole pictures in slots of the shared memory**, with a list of what changed, and a slot is the host's until it gives it back.
8. **`micad` does not read what a driver sends.** It hands over a connection to a guest's port and the descriptor of the shared memory through the runtime API. Reading, checking, copying and making H.264 are on `mica-node`'s side, in a process for each computer with the least rights, so a guest that breaks into it reaches no other computer.

## Consequences

- A third party's driver needs this contract and the device's messages, in any language with protobuf and vsock.
- The settings of a device are checked on the host by the plugin's own schema.
- The suite can run a driver as a plain program on a socket and a file, with no VM.
- The runtime API gains calls that hand over a connection and shared memory (#1372), and `daemon/` still imports no contract but the runtime's.
- A computer with a device on has one more process on the host.
- A change of a device's messages changes both contracts for that device.

## Signs the decision was wrong

- A driver needs two devices to share state so closely that two programs cannot, such as a pointer and a screen under one compositor, and authors work around the contract to do it.
- A guest loses enough time between messages that devices go neutral while the client is well.

## Options considered

- **The host side in `micad`.** It holds every machine of the node and the rights to make them, so a fault in reading one guest's messages would reach them all.
- **The host side inside `mica-node`'s own process.** It serves every computer of the node and holds their credentials.
- **One program for all devices of a plugin.** Its fault would take the screen and the input together. One plugin may still ship several programs that talk to each other in the guest.
- **The driver connects to the host.** A hostile guest could then open connections at will, and the host would have to tell them apart.
- **Through the Guest Agent.** One more hop on the fastest path, and the agent would carry devices it does not know.
- **Stop on the actions connection.** A driver that works through its actions in order would read the stop last.
- **The watchdog on the host.** It dies with the host's program.
- **Messages of its own for each device.** The same screen and pointer would be defined twice inside MICA, with a translation between them.
- **Only the changed parts in a slot.** The host would have to keep and patch a picture made of the guest's claims.
