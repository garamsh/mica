# ADR 0258: The screen drivers run a second time on sway, over the protocols of wlroots, and a picture is whole when the compositor says so

> Status: accepted
> Date: 2027-01-01

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The Driver contract has one implementation of the screen's devices, on Xvfb ([ADR 0214](./0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md)). What it takes from X without saying so shows only once another server passes the same suite. [target.md](../target.md) has a Wayland compositor as that second one.
- A Wayland compositor gives no program the picture or the input of others. Each of the four things a driver needs, the picture, the pointer, the keyboard and the size, takes a protocol beside the core one, and compositors differ in which they have.
- A guest has no GPU and no monitor, and the plugin's programs run without root.
- X says each part of a redraw by itself. The X driver waits a moment for more before it sends a picture.
- Four compositors that Ubuntu 24.04 packages were run in a container ([evidence/wayland.md](../evidence/wayland.md)).

## Decision

1. **The compositor is sway.** It has all four protocols, runs with no GPU, no monitor and no root, shows any number of programs, and comes from the package archive of Debian 12, Debian 13 and Ubuntu 24.04, the bases a plugin is built on. It draws with the processor.
2. **The drivers use protocols and nothing of sway's own**: wlr-screencopy 3 for the picture, wlr-output-management for the size, wlr-virtual-pointer and virtual-keyboard for the input. Another compositor of wlroots can take its place. Only the plugin's configuration is sway's.
3. **The end of a redraw is the compositor's frame.** The driver asks for a copy with the parts that changed, which comes once the compositor has put a frame together from what the programs committed. It gathers nothing and waits for nothing more.
4. **The keyboard brings its layout.** It is the US one, with keys that no keyboard has filled with the characters it lacks. The characters of a text that come next get their keys in the same layout, as many as there are such keys, and a key keeps its character for 100 milliseconds after its use, since a program looks it up later.
5. **What a driver holds is let go when it ends**, as on X. The compositor lets the keys of a keyboard that is gone go. The buttons of a pointer that is gone it keeps, so the driver writes down which are down and where the pointer is, and the next one lets them go.
6. **The drivers are the programs of the X screen, started for the other server.** What a device does with an action, a stop or a lost host is one code, and what the two servers do differently is behind one interface for each device. Both pass one suite and one set of tests.
7. **It is a plugin of its own that nothing turns on by itself.** X stays what `display` gives. One computer has the screen's devices from one of the two, as DC-1 of the contract says.

## Consequences

- The sway screen needs no window manager beside it. It gives a program's window the whole output, or shares the output between them.
- Its picture is tied to its refresh. A loop that waits for each picture takes 17 ms at 60 Hz and 6 ms at 240 Hz. The plugin sets the rate by what is measured in a VM.
- A program for X runs through Xwayland, which starts with the first one and takes about 65 MB. A program that needs the X screen itself, such as a screen recorder, a macro tool that uses XTest or a VNC server of X, sees only the programs of X or nothing.
- A program that locks the pointer or moves it by itself makes the driver's answer for its position wrong, since the compositor tells no client where the pointer is.
- The protocols of wlroots carry its name and are being replaced: ext-image-copy-capture takes screencopy's place from wlroots 0.20. The driver moves to it once the packaged versions have it.

## Alternatives rejected

- **weston.** It has none of the four protocols. Its own way to show and drive a screen is a remote desktop of its own, RDP or VNC.
- **cage.** It has the protocols and takes less memory. It is made for one program, and ends with it.
- **labwc.** It has the protocols and draws windows as Openbox does. Debian 12 has no package of it.
- **A compositor of MICA's own on wlroots or smithay.** The protocols and the drawing would be libraries', and the windows, the focus and Xwayland's programs MICA's to keep right for every program.
- **The portals and PipeWire of GNOME or KDE.** They need a session with D-Bus and a person who permits each capture, and more memory than all of the above.
- **An input method for text**, which gives a program the text itself. Programs of X do not get it, nor those that take no input method.

## Signs the decision was wrong

- A version of sway that a base brings drops one of the protocols, or its output without a monitor.
- Programs that people run in a computer fail on Wayland and through Xwayland both.
- The two servers' halves of a driver need a change each for most changes of the contract.
