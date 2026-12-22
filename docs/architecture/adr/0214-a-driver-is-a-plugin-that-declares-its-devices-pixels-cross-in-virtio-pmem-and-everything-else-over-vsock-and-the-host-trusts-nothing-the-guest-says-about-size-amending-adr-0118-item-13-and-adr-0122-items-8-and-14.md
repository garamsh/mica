# ADR 0214: A driver is a plugin that declares its devices, pixels cross in virtio-pmem and everything else over vsock, and the host trusts nothing the guest says about size, amending ADR 0118 item 13 and ADR 0122 items 8 and 14

> Status: accepted
> Date: 2026-12-22

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- Today a screen is the `display` plugin: one VNC link that carries both the picture and the input ([ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 8). A click until the first redrawn part was seen by the host took 55 to 66 ms through it, measured; a VNC link has no observation number.
- The spike on this repository's branch `spike/drivers` measured other paths on both VMMs; [evidence/drivers.md](../evidence/drivers.md) holds the report. Its numbers are provisional, taken mostly on a busy PC.
- A frame reached the host in 1.2 ms through shared memory and in about 4 to 7 ms through vsock.
- Nothing of this decision is built.

## Decision

1. **A driver is a workspace plugin whose config also declares its devices**: a kind, version, settings and the socket it serves. A third party writes one with the same tool as any plugin, and one conformance test per kind passes it.
2. **Pixels cross in memory that the guest and the host both map, a virtio-pmem device; everything else crosses over vsock.** Both VMMs work the same way. vhost-user is not used.
3. **`monitor` is Xvfb with a capture program that pushes changes, and `pointer` and `keyboard` inject with XTest.** The driver gathers the parts X reports of one redraw before it sends. A Wayland compositor is a later second implementation.
4. **Sound and camera go through PipeWire in the guest.**
5. **The host never trusts guest sizes.** It takes sizes from the message, checks them, copies the pixels into its own sealed pool, and only then hands out a reference. It decodes nothing from a guest outside a confined process.
6. **Who holds a device, and a person's precedence, are decided on the host**, since the user of a computer may be root in it. A person's first input releases the agent's held keys and refuses its later actions until the person releases or has been still for a time the lease names. A person's precedence holds for the session, not for programs already in the computer: an agent with `exec` can inject input inside the guest. The sure ways are halt and pausing the computer.
7. **With no driver on, no process starts and no shared memory is made.** On wake or copy the host makes a new empty shared file, reconnects, asks for a whole frame and releases every key.
8. **`display/v1` stays beside the new devices until garam's screen page uses them, and is then removed.**

## What this amends

- [ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 13: a display is no longer only an image with a VNC port; it is a device with a driver.
- [ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) items 8 and 14: the `display` plugin and its place among the default plugins end once garam's screen page has moved to the session.

## Consequences

- The guest kernel grows by the virtio-pmem and DAX options, and each computer with a screen counts the shared memory in its node's memory accounting.
- The plugin format gains a device declaration, a shared memory request and a settings schema; the Driver port gains shared memory and a restart limit ([evidence/drivers.md](../evidence/drivers.md) section 9).
- The measurements were taken without MICA's confinement, Guest Agent and network; the supervisor must allow the new file.
- p99 is not known.

## Signs the decision was wrong

- With MICA's confinement in place, a VMM cannot map the shared file, or the file costs more memory than a node can give.
- Xvfb shows tearing or partial frames that a user sees, after the driver gathers the parts of a redraw.
- A third party cannot write a driver from the contract and the conformance test alone.

## Options considered

- **VNC as the device contract.** Screen and hands on one link, no observation number, a 55 ms loop.
- **Frames over vsock.** No new device in the guest kernel, about 4 to 7 ms a frame against 1.2 ms.
- **vhost-user.** Firecracker cannot snapshot it, and on Cloud Hypervisor it rules out the fast restore.
- **A Wayland compositor first.** Its loop is tied to its refresh, 17 ms at 60 Hz.
- **Trust the guest's sizes, or hand out the guest's memory without a copy.** A hostile guest could change a frame after the check; the copy costs about 0.5 ms, included in the numbers.
- **Decide holding in the guest.** The user of a computer may be root in it.
- **Remove `display/v1` when the new devices arrive.** garam's screen page uses its port 6080 and would break.
