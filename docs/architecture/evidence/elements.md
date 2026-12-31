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
- Both browsers give the text of a password field as dots, whose number says its length.
- An entry of GTK 4.14 that hides its text gives it whole to `GetText`. One that is no `GtkPasswordEntry` does not say either that it is for a password. `GetStringAtOffset` gives the dot that it draws.
- **A program of GTK 4 tells places within its window alone** and answers 0, 0 for those on the screen. The place that 4.14 tells for an element is that of what is inside its border and padding, with the size of the whole: 16 and 4 pixels from the corner of a button. GTK 3 tells them for what is shown and says for the rest that it is not. WebKitGTK 6 leaves the mark of being shown off two elements around a page that is shown.
- `Cache.GetItems`, which gives many elements at once, is missing in Chrome and in GTK 3, and holds in GTK 4 only what was asked before.
