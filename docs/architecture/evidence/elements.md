# Elements spike: AT-SPI and CDP

The measurements behind [ADR 0257](../adr/0257-the-elements-of-a-screen-are-what-it-shows-read-over-at-spi-from-every-program-the-browser-too-and-a-tree-is-an-observation-for-the-pointer-as-well-as-for-its-nodes.md), made on 2026-12-31. The programs and the workflow are on the branch [`spike/1522-elements`](https://github.com/garamsh/mica/tree/a551e0d5f8581cae2ecfe7644fc59450f97b9bdd/spike/elements).

They ran on GitHub's runner (ubuntu-24.04) with Xvfb, so the numbers compare the two ways and are no target. The page is a long article made for this: 60 parts of paragraphs, lists and 1,800 links, 6,400 elements in Chrome. Its window showed about 160 of them.

| | Chrome over AT-SPI | Firefox 161 over AT-SPI | Chrome over CDP |
|---|---|---|---|
| All elements | 0.73 to 0.89 s, and 0.12 to 0.18 s for their places | 0.40 to 0.44 s, and 0.07 s (3,400) | 0.32 to 0.37 s, and 0.07 to 0.10 s for the layout (10,200 nodes, 4.8 MB) |
| What the window shows | 82 to 118 ms, and 3 to 9 ms for their places | 56 to 61 ms, and 1 ms | no such call |
| From a change on the page to its event | p50 1.4 ms, max 3.0 ms of 76 | not measured | not measured |
| Memory of the browser with nobody asking, and with its tree read | 387 MiB, 435 to 449 MiB | not measured | 449 MiB |

- The client sends 64 calls at a time. One at a time takes 2.0 to 2.2 seconds for all of Chrome's.
- **Chrome joins the accessibility bus when `GNOME_ACCESSIBILITY=1` is in its environment, and gives its pages once a client asks an element for its attributes**, as a screen reader does. The first reading had its window alone, and the one 2 seconds later the page. Without the variable it does not join. With the variable and no such question it gives an empty window, also with `ScreenReaderEnabled` set on the bus.
- Programs find the bus by `AT_SPI_BUS_ADDRESS` alone: Chrome, Firefox, GTK 3 (gedit) and GTK 4 (zenity) joined a bus that no D-Bus session knew.
- A press of a button of the page over AT-SPI ran its script in both browsers. Firefox took a new value for a text field. Chrome has no such interface.
- Firefox gathers what its elements do once it is first asked for that, and says until then that they do nothing.
- Both browsers give the text of a password field as dots, whose number says its length.
- An entry of GTK 4.14 that hides its text gives it whole to `GetText`. One that is no `GtkPasswordEntry` does not say either that it is for a password. `GetStringAtOffset` gives the dot that it draws.
- **A program of GTK 4 tells places within its window alone** and answers 0, 0 for those on the screen. The place that 4.14 tells for an element is that of what is inside its border and padding, with the size of the whole: 16 and 4 pixels from the corner of a button. GTK 3 tells them for what is shown and says for the rest that it is not. WebKitGTK 6 leaves the mark of being shown off two elements around a page that is shown.
- `Cache.GetItems`, which gives many elements at once, is missing in Chrome and in GTK 3, and holds in GTK 4 only what was asked before.

## The driver in a VM

`make test-elements-plugin` starts the `elements` plugin beside the `display` plugin in a VM of 2 vCPUs and logs these, so they can be measured again. They are from the job [164274629386](https://github.com/garamsh/mica/actions/runs/53051461948/job/164274629386) on 2026-12-31 at ab193be20493406e7c81425acae7479ecebfc9ac, on GitHub's runner (ubuntu-24.04). GTK 3 is on Debian 12 and GTK 4 on Ubuntu 24.04; FC is Firecracker and CH Cloud Hypervisor. The client is on the host and speaks the Driver contract over vsock. Times are p50 / p99 in ms.

A window with a button and a text field, whose tree has 24 nodes in 674 bytes (GTK 3) or 25 in 723 (GTK 4):

| | GTK 3, FC | GTK 3, CH | GTK 4, FC | GTK 4, CH |
|---|---|---|---|---|
| From the host's new value for the field until it has the tree with it, 100 times | 12.0 / 16.3 | 13.2 / 17.6 | 43.0 / 61.5 | 47.9 / 66.7 |
| The driver's reading, of these | 9.5 / 13.9 | 10.7 / 15.2 | 40.5 / 59.0 | 45.3 / 63.2 |
| From the watch until its first tree, 20 times | 11.9 / 16.9 | 13.6 / 15.7 | 44.5 / 52.4 | 45.2 / 50.3 |
| Processor time of the driver and its bus, and of the program, over 10 changes in 10 s, nobody watching | 20 and 10 ms | 20 and 10 ms | 10 and 30 ms | 10 and 20 ms |
| The same, watched | 290 and 150 ms | 360 and 160 ms | 940 and 1090 ms | 900 and 1050 ms |
| Processor time of the driver and its bus in 5 s in which only the field's cursor blinked, watched | 0 ms | 0 ms | 0 ms | 10 ms |
| Memory of the driver, the bus and AT-SPI's registry | 9.5 MiB | 9.6 MiB | 9.4 MiB | 9.6 MiB |

A window with more elements than one tree holds, so that the tree stops at 4096 nodes and says it is cut: 88,926 bytes (GTK 3) or 90,085 (GTK 4):

| | GTK 3, FC | GTK 3, CH | GTK 4, FC | GTK 4, CH |
|---|---|---|---|---|
| From the watch until its first tree, 10 times | 609 / 634 | 648 / 701 | 1341 / 1364 | 1390 / 1442 |
| The driver's reading, of these | 606 / 630 | 644 / 691 | 1337 / 1361 | 1387 / 1439 |
| Processor time of the driver and its bus, and of the program, over 3 changes, watched | 2.03 and 0.96 s in 9 s | 2.08 and 0.99 s in 10 s | 3.20 and 3.95 s in 20 s | 3.24 and 4.01 s in 20 s |
| The same, nobody watching, in 3 s | 0 and 0 ms | 0 and 0 ms | 0 and 20 ms | 0 and 30 ms |

- After a reading, the driver leaves the programs four times as long as it took before it reads again (`REST` in `drivers/crates/device-driver/src/elements.rs`). Changes of the large window therefore reach the host seconds apart.
- How long a reading takes differs between runners: an earlier run the same day read the large window's first tree in p50 2.0 s (GTK 4) and 0.82 s (GTK 3) on Firecracker ([164259190317](https://github.com/garamsh/mica/actions/runs/53046763441/job/164259190317), at a1fbb2ad4b22d196ea66044534756480da8ccf3b).
