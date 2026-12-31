# The Driver contract

What the host of a computer may ask of the program that drives one device in the guest, and how a workspace plugin declares that device: version `v1alpha1` ([ADR 0233](./adr/0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md), after [ADR 0214](./adr/0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md)). The encoding is `lib/computerapi/proto/mica/driver/`, and a device's own messages are those of the [Computer contract](./computer.md). A `[DC-<n>]` tag names a requirement, and each scenario of the conformance suite, `lib/computerapi/driver/v1alpha1/drivertest/`, names those it covers. The VMM Driver port is another thing: [driver.md](./driver.md).

**A node turns devices on only where its operator gave `mica-node` the program that reads them**, `--device-reader`; the install bundle does with `node.devices.enabled`, off by default ([cluster-install.md](../operations/cluster-install.md) §Values). `drivers/` has the drivers of a screen, the monitor, the pointer and the keyboard, for X and for a Wayland compositor, the speaker and the microphone of a sound server, and the elements of what the screen shows. A fake driver of any of the devices, `lib/computerapi/driver/v1alpha1/driverfake/`, stands in for one in a host's tests. The sessions of a computer use every one of them ([computer.md](./computer.md)).

## The declaration

A plugin's config blob lists its devices under `drivers`. The Go type and the JSON schema are `lib/computerapi/driver/v1alpha1/`.

| Field | Holds |
|---|---|
| `kind` | the device and its version, such as `monitor/v1alpha1` |
| `contract` | the version of this contract the driver serves, `v1alpha1` |
| `service` | the plugin's service that is the driver's program, by its name: the base name of its program |
| `port` | the vsock port it listens on, 1025 or above; 1024 is the Guest Agent's |
| `settings` | a JSON schema of the settings a user may give; absent when there are none |
| `sharedMemory` | `slots`, 2 to 16, and `slotBytes`, 4096 to 268435456 and a multiple of 4096: the memory for frames; only for a monitor, and required there |

- **[DC-1]** A computer runs at most one driver of a device, whatever its version, and two drivers that are on have two ports. Within a plugin's list the whole list is refused. Between plugins the earlier in the Sandbox's list keeps the device or the port, and the later one's status names both.
- A slot holds the largest picture the monitor can make, `Ready.max_size` or else `size`, rows of `stride` bytes and all. The host adds what the VMM needs around the slots, such as the alignment and the first 2 MiB of a virtio-pmem file, and refuses to turn on a device that asks for more than its operator allows.
- `settings` is a schema of JSON Schema 2020-12, at most 64 KiB, and refers to nothing outside itself: every `$ref` and `$dynamicRef` begins with `#`, and every `$schema` in it, at any depth, is that of 2020-12. The host checks settings with a validator that opens no file and no connection.
- **What the host does not know is left out alone**: a declaration of another `contract`, or of a `kind` this version of the contract does not name. The plugin's other devices work, and its status says what was left out and why.
- **A declaration of a kind the host knows that breaks a rule has the whole list refused.** None of the plugin's devices is turned on, and its status says why. A field with a name the host does not know is ignored.
- **A Feature declares its devices as `customizations.mica.drivers` in its `devcontainer-feature.json`**, the list as the config blob holds it. `mica plugin build` copies it, and is stricter than a host, since who builds a plugin can correct it: it refuses what a host would refuse or leave out, a field with a name that is not in the table, a driver whose program is not among the services the build was given, and one service for two devices. What a Feature it depends on declares is left out.
- The service of a driver runs only while its device is on. The Guest Agent starts it again when it ends, with a growing delay, unless the plugin's `restart` says otherwise ([ADR 0249](./adr/0249-a-plugin-says-by-a-services-name-whether-it-is-started-again-no-on-failure-or-always-a-drivers-always-unless-it-says-amending-adr-0122-item-4.md)).
- The JSON schema and the Go type take the same lists, which a test holds them to.

## Turning a device on

- **A device is on when the Sandbox's list of plugins says so**, in the `devices` of its plugin's entry, with its settings ([ADR 0248](./adr/0248-a-plugins-entry-in-the-sandboxs-list-names-the-devices-that-are-on-with-their-settings-and-a-device-two-plugins-drive-stays-with-the-earlier-amending-adr-0122-item-9.md)). No device is on by itself. The list is [workspace.md](./workspace.md)'s.
- With no device on, a VM has no process that reads it, no shared memory and no driver running. The shared memory is taken from the VM when its monitor is turned off; where that fails or takes more than 2 seconds, `mica-node` goes on with the VM's plugins and tries again in a later pass, once `micad` has answered the call before: `micad` goes on with a call its client gave up, and a stop of the VM takes its turn after it. A template's Machine never has one, so a snapshot of it holds none.
- A list turns on at most 16 devices; one with more is refused whole.
- A device is not turned on, and its plugin stays merged with a status that says why, when the plugin does not declare it, when an earlier plugin has the device or the port, when its slots take more than the operator's `--device-memory-limit`, or when the VM's Guest Agent does not run drivers.
- Turning a device on or off opens the VM's other devices anew too.
- The settings are checked against the declaration's schema in the process that reads the guest, before the driver gets them. Settings that do not fit are a failed start.
- A VM's devices are put down before it is paused, and opened again once it runs.
- `--device-reader`, `--device-reader-cgroup` and `--device-reader-users` name the program, the cgroup its processes are in and the users they run as. `--device-readers-memory-limit` is the most memory they have together. `mica-node` does not start where they cannot be used.

## Connections

- **[DC-2] The host connects.** The driver listens, and the host opens two connections to its port: one for actions and one for stop. The first message of each is a `Preamble` that names the device, the channel and the pair. Each message is its length, four bytes with the highest first, then the protobuf message, of at most 1 MiB.
- A driver takes connections only from the host, vsock CID 2, so no other program in the guest can take the host's place.
- **[DC-3] `Open` starts the device** once both connections are there, and `Ready` answers what it offers, or `Fault` why it cannot. The host ends the connection to a driver that answers neither within 10 seconds. Settings that the declaration's schema refuses are the host's to refuse.
- **[DC-4] One pair at a time.** The host draws a random number for its two connections and gives it in both. The first connection with a new number ends both connections of the pair before it, whose end the driver may not have seen, as after a wake, and makes the device neutral. What still comes from an old pair, its end too, does nothing to the new one: the driver keeps the numbers of the last 8 pairs that ended, and closes a connection that comes with one of them.
- **[DC-5] The end of either connection ends the pair**: the driver closes the other one, and the device goes neutral. So no action is done without a stop connection. A connection whose partner does not come within 5 seconds is closed.
- **Neutral** is keys and buttons up and sound to the computer stopped, with every action that has not ended ended as cancelled. It ends no watch.
- **[DC-16] Unknown fields.** A `Perform` with a field the driver does not know, at any depth, ends as failed and does nothing. In every other message an unknown field is ignored, by both sides. An action whose `Outcome` the host does not know ends as uncertain, and the connection goes on.

## Stop

- **[DC-6] Stop has a connection of its own.** A `StopRequest` makes the device neutral, ends every action as cancelled that has not ended, and sets a new epoch. `StopAnswer` comes once that is so. Actions that wait on the other connection do not delay it. The host sends a `Perform` of the new epoch only after the `StopAnswer`, since the two connections have no order between them. A driver that has not answered within 1 second is treated as one that ended, so its actions end as uncertain.
- The epoch here is the device's, between its host and its driver. A session's epoch is another number, and the host keeps the two apart.
- **[DC-7]** A `Perform` whose epoch is not the device's ends as `OLD_EPOCH` and does nothing.
- **[DC-8] A silent host makes the device neutral.** A driver that takes actions declares `max_silence`, from 500 milliseconds to 5 seconds, and the host ends the connection to one that declares another. When it holds or does anything and no message came for that long, it goes neutral by itself, says `WentNeutral` with its epoch after the ends of the actions that cancelled, and ends every `Perform` as `OLD_EPOCH` until a stop gives it a new epoch. The host ignores a `WentNeutral` of an epoch before that of its latest stop, which it may read after the `StopAnswer`, and ends the connection to a driver that names one after it. The host sends `KeepAlive` at least three times in that span while a client holds the device.

## Actions and observations

- **[DC-9] Every `Perform` has one end**, and actions are done in the order they came. An action that cannot begin within `valid_for` ends as expired.
- **[DC-10]** An end says what was really applied. After an action that changed it, a pointer or keyboard sends its state.
- **[DC-11] Nothing is observed until `Watch` asks**, and nothing after `Off`.
- **[DC-12]** An event names the actions done since the one before it, so the frame that shows a click can be told. It names the latest 4096 when there were more. Those it leaves out were done before the ones it names, and their ends came before this event, so the host takes an event that names 4096 as showing every action that ended before them too.
- **[DC-17] A tree fits its message.** It is cut after as many nodes as `max_nodes` allows and as fit in 1,000,000 bytes. `cut` says that the tree is not all that the screen shows: for that, for a name or a value that was cut, or for a program that did not answer and is missing, which the driver asks again by itself ([ADR 0258](./adr/0258-a-tree-that-misses-a-program-says-that-it-is-cut-and-the-program-is-asked-again-after-a-wait-that-doubles-amending-adr-0257-items-4-and-5.md)). The nodes of a tree can be named for 120 seconds after it was sent. A client may name them for 60 (CC-18), so an action that was taken in time and waited still finds them.
- **[DC-18] A tree is one.** Each node has an id of its own above 0 and comes after its parent. `read_ns` says how long before it was sent its reading began, at most 60 seconds. The host ends the connection to a driver that sends another.
- A position is in pixels of the monitor; the host has converted it.

## Pixels

- **[DC-13]** A monitor writes the whole picture into a free slot of the shared memory, then sends the `Frame` that names it. It does not write that slot again until `ReleaseSlot`. With no slot free it waits, then sends the newest picture and counts the ones it left out. A picture is at most 16384 pixels wide and 16384 high.
- **[DC-14]** The parts of one redraw are gathered into one frame, and a frame lists what changed.
- **[DC-15]** `SendWhole` is answered by a frame or tree marked whole, changed or not, that names it in `answers`. One answer may stand for several: it names the latest.
- After a wake the host gives new, empty memory with a new `pool` in a new `Open`.
- The memory is a file of root's that the group 61101 opens too ([guest.md](./guest.md)), so a driver of a monitor runs as root or in that group.

## Who reads the guest's messages

- `micad` reads none of them, and `daemon/` does not import this contract. It hands over two things: a connection to a port of the guest, and the shared memory ([ADR 0236](./adr/0236-the-reader-of-a-guests-messages-is-not-trusted-and-ends-with-mica-node-and-micad-hands-it-descriptors-on-a-socket-of-their-own-for-a-ticket-amending-adr-0233-item-8.md)).
  - `ConnectGuestPort` and `OpenSharedMemory` of the runtime API name the Machine and what is wanted ([runtime-api.md](./runtime-api.md)). The runtime API is gRPC, which carries no descriptor, so its answer is a ticket: 32 random bytes, good once and for 10 seconds. It is for this run of the Machine and for the one port or memory that was asked for, so a Machine made anew under the same name does not answer to it.
  - A ticket is written to no log. `micad` bounds how many wait to be used, and how long a connection to the second socket may take to bring one.
  - The client gives the ticket on a second Unix socket of `micad`, beside the runtime API's and with the same owner and mode. The answer is the descriptor, by `SCM_RIGHTS`, or an error, and the connection ends.
- They are read, checked and copied on `mica-node`'s side, in a process of each computer's own with the least rights: no network, no files but what it was handed, no credential. What a guest does to that process reaches no other computer. It gets its descriptors from `mica-node`, and none by itself. The H.264 for a network is made there too, once for a computer's screen, by an encoder of MICA's own, `host/internal/devices/h264/` ([ADR 0255](./adr/0255-the-h264-of-a-computers-screen-is-written-by-an-encoder-of-micas-own-in-the-process-that-reads-the-guest-and-a-slow-client-goes-on-with-a-whole-picture.md)). It writes at most 60 pictures and about 8 MiB a second, so that an answer to a stop waits behind none.
- **That process has a memory limit.** A pool that was closed stays in memory for as long as a client keeps its descriptor, and the pools count against the limit. What a caller can make it keep is bounded (CC-42 of [computer.md](./computer.md)). Past the limit the process ends, and only that computer's devices go down until it is started again.
- **It ends when its connection to `mica-node` does.** It sends `KeepAlive` for a client only `mica-node` knows, so it must not outlive it: the drivers then hear nothing and go neutral (DC-8).
- **The kernel holds it, not its own code**, since a guest may have broken into it ([ADR 0246](./adr/0246-the-program-that-reads-a-computers-guest-is-a-process-of-mica-nodes-that-the-kernel-holds-in-an-empty-root-empty-namespaces-a-memory-limit-and-a-list-of-system-calls.md)). `host/internal/devices/confine/` starts it.
  - Its root directory holds the program alone. It has a network, a PID, an IPC and a UTS namespace of its own, a user that is not root and that no other of these processes runs as, since the kernel counts some of what a process holds for its user, and of `mica-node`'s descriptors only its connection.
  - A cgroup limits its memory, with no swap, and its threads. The shared memory it made counts there too. All these processes together have a small share of a busy node's processors, and each as much as another. Without the cgroup it does not start.
  - **All these processes together have a memory limit too**, `--device-readers-memory-limit`, since what they have is in no Pod's request. Above it the kernel ends one of them, which may be another VM's than the one that took the most: it goes by the memory a process has mapped, and the limit counts what a process only wrote to memory it made, too. The devices of the VM whose process ended are opened again. Where the node itself has no memory left, the kernel ends these before anything else (`oom_score_adj` 1000).
  - It is killed when `mica-node` ends, whatever it does about its connection, and a new `mica-node` ends what an earlier one left.
  - Before it reads anything it gives up every system call but those of the Go runtime and those that read, write and map what it was handed. Any other ends it: one that opens a file, makes a socket, starts a program, reaches another process, maps memory as code, or takes back one of these.
- **`mica-node` does not trust it either**, since a guest may have broken into it. It checks each message before it uses it: its length, at most 1 MiB and 64 KiB for what it is relayed in; before it decodes it, how many messages are inside, at most 16 in what it is relayed in, and for a tree by the `max_nodes` the device offered; that a number in it names an action, a watch, a pool or a slot that is there; that a frame's rows fit its slot; and that a size, a position, a code or a sample's number that comes back is one there can be. It checks a pool's descriptor before a client gets it: that it is a memfd as large as its slots, sealed so that nobody can resize it, change the seals or map it for writing from then on. What fails ends the process. When a device was told to become neutral, the process answers for a silent driver after 1 second, by taking it as ended. `mica-node` measures too, and ends the process when it has no answer after 1.5 seconds. It cannot check the H.264, which only a client decodes: it bounds a picture to 4 MiB and takes it only of a picture it was told of, in their order.
- What the sessions of a computer ask of this side, and what it tells them, is the Go interface `host/internal/devices/`. This side keeps the connections, the memory, the pools, the record of what changed on the screen, which it tells by the pixels it copied and not by what the driver says, and the epoch of each device. The sessions keep the leases, the roles, the order and expiry of actions, the generation and the session's epoch, and turn a position into a pixel. The sessions are `host/internal/node/session/`.
- The host's end of one driver, with its epoch, its silence and every check of what it says, is `host/internal/devices/driver/`. The process of the computer runs it: `host/internal/devices/reader/`, built as `host/cmd/mica-device-reader/`. It says what it was told in the messages of `host/proto/mica/devicereader/`, which are no public contract: a node ships both ends together.
- `mica-node`'s side of one computer is `host/internal/devices/computer/`: it has the process started, opens the devices, and checks each message. `mica-node` makes one for each VM that has a device on (`host/internal/node/computers.go`).

## Restart

A driver ends when either of its connections does, when it is silent at a stop, or when it breaks the contract. `mica-node` opens the device again by itself ([ADR 0247](./adr/0247-a-driver-that-ends-again-and-again-is-started-after-at-most-30-seconds-and-given-up-after-ten-ends-in-a-row-until-the-computer-wakes.md)):

- **The wait before the next start is 250 milliseconds and doubles with each end in a row, up to 30 seconds.** An attempt that never came up counts as an end. The end of one that was up for a minute is the first again.
- **After the tenth end in a row the device is given up** until the computer wakes or its devices are made anew. It stays among the capabilities, and whatever is asked of it is answered as of a device that is down. The other devices go on.
- The process that reads the guest is started again by the same rule, with a count of its own. Every device of the computer is down while it is not there.
- Each start gives a monitor new and empty memory, and the pictures of the watches that were open go on in new pools. An action that had no end ends as uncertain first.
- The Guest Agent starts the driver's program again when it ends, unless the plugin's `restart` says otherwise, by waits of its own ([guest.md](./guest.md)), and does not give up: what is given up is the opening, which costs the host.
- While the computer sleeps nothing is started, and a wake begins the count anew.

## What the host does not trust

The guest may be hostile, since the user of a computer may be root in it. These bind the host side of #1372, and a suite for a driver cannot show them:

- It checks that a frame's slot exists, its stride holds its width, and its rows fit the slot, copies it, and only then hands out a reference. A frame that fails ends the connection.
- It bounds what it reads and what waits to be sent, and a driver that breaks the contract, or has not read within 5 seconds what was sent to it, is treated as one that ended.
- It reads the shared memory by `pread` and maps none of it, since a map ends the process where the file was cut short. The guest may write a slot while it is copied, so a picture may be torn and is never more than its bytes.
- It ends the connection to a driver whose `Ready` offers more than 64 formats or buttons, or a `max_nodes` above 16,384. It does not lower the offer to the most by itself.
- **It bounds what there is to check of settings before it checks them.** A schema nested more than 64 deep, one that refers to itself, and one with a `$recursiveRef` or a `$dynamicRef` to a `$dynamicAnchor` are refused. So is one of more than 10,000 parts, or whose parts times the bytes of the settings are above 1,048,576, where each part counts as often as something refers to it, and with it the names it requires, the values it lists and the length of its patterns. A pattern has at most 1,024 bytes, and all of a schema's have at most 10,000 characters once what they repeat is written out. A number, in the schema or the settings, has at most 100 digits and an exponent of at most 1,000 either way. A fault of the validator is an answer that the settings cannot be checked, and ends no other device. The status names the first setting that does not fit.
- **It bounds how much a guest says in a second**, for each device, since `mica-node` serves every computer of the node (`host/internal/devices/driver/pace.go`). A monitor gets at most 60 slots back a second, so it sends no more frames. The other messages have a bound on their number, and all have one on their bytes, several times what a driver says in use. Fields the host does not know are left out where a message is read, so they reach no other program. What is above a bound is read late, and a stop does not wait for it: the ends of the actions are read at once, and what is above is left out.
- **Nobody waits for what a stop left out.** Once the stop is over the host asks a monitor or the elements for a whole picture or tree, whose answer stands for every `SendWhole` before it, and tells the latest state of a pointer or a keyboard. The next event that is told names the actions of those left out. A picture or tree is not told late, since it would be taken to show the actions that ended meanwhile. Sound is not left out.
- It decodes nothing from a guest outside a confined process.
- It believes nothing of `happened_ns`, which it passes on as the guest's word.
- It keeps the action's expiry, the holder of a device and the person's precedence itself.

## Rationale

ADR 0233 and ADR 0236 hold the choices and what each rejected. The measurements are in [evidence/drivers.md](./evidence/drivers.md).

## Open questions

- Whether a driver's program should run with fewer rights in the guest than it has now, those of the plugin's other services: a user of the computer may be root there already, so it would protect the driver from the user's programs and not the host.
