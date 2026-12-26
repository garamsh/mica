# The Driver contract

What the host of a computer may ask of the program that drives one device in the guest, and how a workspace plugin declares that device: version `v1alpha1` ([ADR 0233](./adr/0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md), after [ADR 0214](./adr/0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md)). The encoding is `lib/computerapi/proto/mica/driver/`, and a device's own messages are those of the [Computer contract](./computer.md). A `[DC-<n>]` tag names a requirement, and each scenario of the conformance suite, `lib/computerapi/driver/v1alpha1/drivertest/`, names those it covers. The VMM Driver port is another thing: [driver.md](./driver.md).

**The contract is defined; no driver and no host side of it exist yet.** A fake driver of any of the devices, `lib/computerapi/driver/v1alpha1/driverfake/`, stands in for one in a host's tests. [#1372](https://github.com/garamsh/mica/issues/1372) builds the host side and the declaration's place in the plugin format, [#1374](https://github.com/garamsh/mica/issues/1374) and [#1375](https://github.com/garamsh/mica/issues/1375) the drivers.

## The declaration

A plugin's config blob lists its devices under `drivers`. The Go type and the JSON schema are `lib/computerapi/driver/v1alpha1/`.

| Field | Holds |
|---|---|
| `kind` | the device and its version, such as `monitor/v1alpha1` |
| `contract` | the version of this contract the driver serves, `v1alpha1` |
| `service` | the plugin's service that is the driver's program |
| `port` | the vsock port it listens on, 1025 or above; 1024 is the Guest Agent's |
| `settings` | a JSON schema of the settings a user may give; absent when there are none |
| `sharedMemoryBytes` | the memory the device needs shared with the host; only for a monitor, and required there |

- **[DC-1]** A computer runs at most one driver of a kind, and two drivers that are on have two ports.
- The service of a driver runs only while its device is on. It is started again when it ends, with a growing delay.

## Connections

- **[DC-2] The host connects.** The driver listens, and the host opens two connections to its port: one for actions and one for stop. The first message of each is a `Preamble` that names the device and the channel. Each message is its length, four bytes with the highest first, then the protobuf message, of at most 1 MiB.
- **[DC-3] `Open` starts the device**, and `Ready` answers what it offers, or `Fault` why it cannot. Settings that the declaration's schema refuses are the host's to refuse.
- **[DC-4] One host at a time.** A new actions connection takes the place of the one before it, whose end the driver may not have seen, as after a wake.
- **[DC-5] The end of either connection makes the device neutral**: keys and buttons up, sound stopped.
- **[DC-16] Unknown fields.** A `Perform` with a field the driver does not know, at any depth, ends as failed and does nothing. In every other message an unknown field is ignored, by both sides.

## Stop

- **[DC-6] Stop has a connection of its own.** A `StopRequest` makes the device neutral, ends every action as cancelled that has not ended, and sets a new epoch. `StopAnswer` comes once that is so. Actions that wait on the other connection do not delay it.
- **[DC-7]** A `Perform` whose epoch is not the device's ends as `OLD_EPOCH` and does nothing.
- **[DC-8] A silent host makes the device neutral.** A driver that takes actions declares `max_silence`, at most 5 seconds. When it holds or does anything and no message came for that long, it goes neutral by itself, says `WentNeutral`, and takes no action until a stop gives it a new epoch. The host sends `KeepAlive` at least three times in that span while a client holds the device.

## Actions and observations

- **[DC-9] Every `Perform` has one end**, and actions are done in the order they came. An action that cannot begin within `valid_for` ends as expired.
- **[DC-10]** An end says what was really applied. After an action that changed it, a pointer or keyboard sends its state.
- **[DC-11] Nothing is observed until `Watch` asks**, and nothing after `Off`.
- **[DC-12]** An event names the actions done since the one before it, so the frame that shows a click can be told.
- A position is in pixels of the monitor; the host has converted it.

## Pixels

- **[DC-13]** A monitor writes the whole picture into a free slot of the shared memory, then sends the `Frame` that names it. It does not write that slot again until `ReleaseSlot`. With no slot free it waits, then sends the newest picture and counts the ones it left out.
- **[DC-14]** The parts of one redraw are gathered into one frame, and a frame lists what changed.
- **[DC-15]** `SendWhole` is answered by a frame or tree marked whole, changed or not.
- After a wake the host gives new, empty memory with a new `pool` in a new `Open`.

## What the host does not trust

The guest may be hostile, since the user of a computer may be root in it. These bind the host side of #1372, and a suite for a driver cannot show them:

- It checks that a frame's slot exists, its stride holds its width, and its rows fit the slot, copies it, and only then hands out a reference. A frame that fails ends the connection.
- It bounds what it reads, and a driver that breaks the contract is treated as one that ended.
- It decodes nothing from a guest outside a confined process.
- It keeps the action's expiry, the holder of a device and the person's precedence itself.

## Rationale

ADR 0233 holds the choices and what each rejected. The measurements are in [evidence/drivers.md](./evidence/drivers.md).

## Open questions

- How `mica plugin build` takes the declaration from a Feature: [#1372](https://github.com/garamsh/mica/issues/1372).
- The user a driver's program runs as, and its rights in the guest: #1372.
