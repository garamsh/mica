# ADR 0248: A plugin's entry in the Sandbox's list names the devices that are on, with their settings, and a device two plugins drive stays with the earlier, amending ADR 0122 item 9

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- A plugin declares the devices it has drivers of in its config ([ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md)), and a driver runs only while its device is on. Nothing yet says who turns a device on, and where its settings are given.
- The Sandbox's list of plugins is `{"name", "ref", "options", "enabled"}` ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 9). `options` are those the plugin was built with, and are not read on a node.
- A plugin and a node are of different ages. A plugin may declare a device the node does not know, or serve a version of the contract it does not.
- Two plugins of one list may each have a driver of one device, or two drivers on one port, which a computer cannot have on together (DC-1).

## Decision

1. **An entry has `devices`**, an object with each device that is on by its kind, such as `pointer/v1alpha1`, and its settings, an object that may be empty. A device that is not there is off, so a plugin that is only enabled starts no driver.
2. **A driver's program runs only while its device is on**, in a template's Machine never. The program of a declaration the node refuses or does not know does not run.
3. **The earlier plugin of the list keeps a device and a port.** The later one's is not turned on, and the status of its plugin names both plugins. Whether the earlier one's works does not change that.
4. **A device that is not turned on leaves its plugin merged.** The plugin's state is `Failed` with `DeviceRefused`, with `DeviceFailed` for a driver that was given up, and `RestartRequired` with `AgentLacksDrivers` where the Guest Agent is too old.
5. **What a node does not know, it leaves out and says so.** A declaration of a kind or of a version of the contract it does not know is left out alone, and the plugin's status names it. A declaration of a kind it knows that breaks a rule has the plugin's whole list refused.
6. **`mica plugin build` refuses all of these**, a field with another name, and one service for two devices, since who builds a plugin can correct it.
7. **The settings are checked in the process that reads the guest**, against the schema the plugin declared. The schema comes from the plugin, and one that is slow to check costs that process and not `mica-node`.

## What this amends

- ADR 0122 item 9's entry gains `devices`. A list without it means what it did.

## Consequences

- A client that turns a device on writes the annotation, and needs no permission it did not have.
- A node of an earlier release refuses a whole list that has a `devices`, as it does any field it does not know, and leaves the plugins as they were. Such a list is for a cluster whose nodes are all of the new release.
- Adding a plugin at the end of a list turns no device off. Moving one to the front may.

## Signs the decision was wrong

- Users write the settings of a device into `options`, or the same settings in every Sandbox.
- Lists keep a plugin that drives nothing since an earlier one has the device, and nobody notices.

## Options considered

- **Every declared device is on.** A plugin installed for its tools would start programs, make shared memory and start a process on the node that nobody asked for.
- **An annotation of its own for devices.** Two lists that name the same plugins can disagree, and a change of both is not one change.
- **Refuse the device of both plugins.** Then adding a plugin turns off a device that worked, and whoever uses the computer loses its screen by it.
- **Refuse a plugin whose device is refused.** Its tools would go with it, for a fault that is not theirs.
- **Refuse a whole list for a kind that is not known.** A plugin could then add a device of a newer version only once every node knows it.
