# ADR 0257: The elements of a screen are what it shows, read over AT-SPI from every program, the browser too, and a tree is an observation for the pointer as well as for its nodes

> Status: accepted
> Date: 2026-12-31

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

- The device `elements` gives a client the buttons and the text of a screen, so that it need not guess them from pixels. Its messages are in both contracts since [ADR 0233](./0233-the-driver-contracts-v1alpha1-is-one-program-for-each-device-on-a-vsock-port-with-a-stop-connection-of-its-own-declared-under-drivers-in-the-plugins-config.md), and no driver of it exists. [computer.md](../computer.md) left open how a tree and a frame are joined under one observation.
- The plan was two sources: the browser over its debugging protocol, CDP, and other programs over AT-SPI, the accessibility interface of Linux desktops. A connection of CDP controls the whole browser, its cookies and its pages. The driver was to hold it alone.
- The two ways were measured on 2026-12-31 on a page of 6,400 elements ([evidence/elements.md](../evidence/elements.md)). Over AT-SPI Chrome gave what its window showed, 160 elements, in 85 milliseconds with their places, and the whole page in 0.9 seconds. Over CDP it gave the whole page in 0.4 to 0.5 seconds, and it has no call for the part that is shown. A change reached an AT-SPI client after 1.4 milliseconds.
- Chrome and Firefox give their tree over AT-SPI with no flag, when two variables are in their environment and a client asks as a screen reader does.
- The picture and the tree come from different programs of the guest, with no clock or transaction in common. No order of reading makes them of one moment.

## Decision

1. **AT-SPI is the one source, for the browser too.** Nothing opens CDP, so there is no connection to guard.
2. **A tree holds what the screen shows.** What is scrolled away, hidden or in a window that is not shown is left out, and comes once it is shown. An element that only arranges others, with no role, name, value or focus to give, is left out, and its children take its place.
3. **The value of a password field is never told.** Its node says the role and the name. The same holds for a field that draws other characters than it holds, whatever it says it is for.
4. **A tree is read again when a program says that something changed or the screen did**, and once more 250 milliseconds after the last change, since a program may tell its elements' new places after it drew them. It is sent when it differs from the one before. Between two readings the driver rests at least four times as long as the last one took, and at least 50 milliseconds, since a program answers with the thread that draws it. The first tree after an action, and one that the host asks for, wait for no rest. Nothing is read, and no program is asked for its changes, while nobody watches.
5. **A tree has at most 4,096 nodes**, windows from the front to the back, within the 1,000,000 bytes of the contract. A name or value is cut at 4,096 bytes. `cut` says when any of these was reached. A program that does not answer within 500 milliseconds is left out of that tree, and no reading takes longer than 2 seconds.
6. **A tree is an observation for the pointer as well.** Its bounds are pixels of the monitor, so an action with a position may name a tree in place of a frame, and the position is then a pixel of the monitor. A client that has read a tree needs no frame to click what it names. That is the one observation that the picture and the tree are joined under.
7. **`unchanged` holds for a tree too, counted from when its reading began.** A tree says how long it took to read, `read_ns`. The host takes that from the time the tree came to it, and refuses the action when the part changed in a frame that came after. A duration needs no clock in common, and a change that the tree may have missed always counts. One that it had seen may count as well, and the client looks again.
8. **`Invoke`, `Focus` and `SetValue` go to the program over AT-SPI**, and not through the pointer or the keyboard, which another client may hold. Where a program offers no such act for the element, the action ends as failed and says so. Chrome takes no value this way: a client focuses the field and types.
9. **The accessibility bus is the plugin's own**, apart from any D-Bus session, at one address for every program of the computer. The plugin's environment names it. It runs while the device is on, and some seconds longer than its driver, so that a driver that is started again finds the programs that were on it. Any program of the guest may use it, as any may use the X screen.
10. **The driver is a Feature of its own, `plugins/elements/`**, for a computer whose `display` plugin has a screen.

## Consequences

- The contract gets `read_ns` in `Tree`, and its rules say that a pointer's action may name a tree. Both contracts are `v1alpha1`, and no session serves the elements yet, so nobody's program changes.
- A client reads a long page by scrolling, as a person does. A program that wants the whole page in one piece runs in the computer and fetches it.
- A program that was started before the plugin was turned on is not in the tree until it is started again.
- With the device on, a browser keeps its accessibility tree up to date, which takes it memory and time. In the measurement that was 40 to 60 MiB of 400.
- Programs that draw their own surface and offer nothing over AT-SPI are one element or none.

## Alternatives rejected

- **CDP for the browser.** It is slower for what is shown, needs a second session for each frame of another site, and is a way to take the browser over. The browser opens it only by a flag at its start, so the driver would have to start the browser itself.
- **One message with a frame and a tree in it.** It would say that both are of one moment, which nothing can make true, and would hold the picture back for the tree.
- **Reading again until the screen stood still meanwhile.** A page with a clock or a film never stands still.
- **The time that the guest gives** as the start of the reading: its clock is not the host's.
- **Typing the value where a program takes none.** The keyboard may be another client's, and half of a text may be there when it is stopped.

## Signs the decision was wrong

- Clients ask for text that is scrolled away more often than they act on what is shown.
- Actions with `unchanged` that name a tree are refused although nothing moved.
- A browser stops giving its tree without a screen reader or a flag.
