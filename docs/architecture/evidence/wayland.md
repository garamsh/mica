# Wayland spike: which compositor draws a screen nobody sits at

The measurements behind [ADR 0259](../adr/0259-the-screen-drivers-run-a-second-time-on-sway-over-the-protocols-of-wlroots-and-a-picture-is-whole-when-the-compositor-says-so.md), made on 2027-01-01. The programs are on the branch [`spike/1556-wayland`](https://github.com/garamsh/mica/tree/22f858a6484690cfadd460afc9bd8da0588309de/spike/wayland), whose `run.sh` prints all of the first two tables.

They ran in a container of Ubuntu 24.04 on a shared machine of 4 vCPUs with no GPU and no `/dev/dri`, as a user who is not root, so the numbers compare the programs and are no target. The output is 1280x800. `WLR_BACKENDS=headless` makes it without a monitor, and `WLR_RENDERER=pixman` draws it with the processor. The same two paths of sway were measured in VMs before ([drivers.md](./drivers.md) sections 3 to 5): a whole loop takes 17 ms at 60 Hz and 6 ms at 240 Hz.

| | sway 1.9 | labwc 0.7.1 | cage 0.1.5 | weston 13.0 |
|---|---|---|---|---|
| Runs with no GPU and no root | yes | yes | yes | yes |
| Gives its picture, with the parts that changed | wlr-screencopy 3 | wlr-screencopy 3 | wlr-screencopy 3 | no such protocol |
| Takes a pointer | wlr-virtual-pointer 2 | wlr-virtual-pointer 2 | wlr-virtual-pointer 2 | no such protocol |
| Takes a keyboard with a layout of its own | virtual-keyboard 1 | virtual-keyboard 1 | virtual-keyboard 1 | no such protocol |
| Changes the size of its output | wlr-output-management 4 | wlr-output-management 4 | wlr-output-management 4 | no such protocol |
| Memory with no program on it, RSS and PSS | 20.6 and 19.3 MB | 26.6 and 23.2 MB | 12.2 and 11.0 MB | 18.5 and 11.7 MB |
| Shows more than one program | yes | yes | no, it ends with its one program | yes |

Xvfb of the same size took 65.9 and 64.5 MB there, and needs a window manager beside it.

| sway, from a click until the picture with what the program drew for it, 100 times | p50 | p99 |
|---|---|---|
| 60 Hz | 6.5 ms | 9.4 ms |
| 120 Hz | 6.2 ms | 7.1 ms |
| 240 Hz | 6.3 ms | 8.4 ms |

- The time is from the driver's click to a program with a window, which draws 8 by 8 pixels, to the copy of the whole output. The copy said that these 64 pixels changed and nothing else.
- **A copy is of one frame of the compositor.** `copy_with_damage` waits until something changed, and copies after the compositor put together all that the programs committed. Nothing has to be gathered, and there is no moment to guess after which a redraw is over.
- A pointer that moves ends the wait as well, with a change of 13 by 16 pixels, though the copy leaves the pointer out. The driver compares such a copy with the one before and sends what differs.
- The seat has no pointer and no keyboard until a driver makes one. What was typed in the first moments after that is lost for a program that has not asked for the keyboard yet.
- **When a virtual keyboard ends, the compositor lets its keys go**: a key that was down in it came up for the program as the connection closed. A virtual pointer's button stays down.
- The layout is the virtual keyboard's own. Hangul went in by a layout that has the character on a key no keyboard has.

## Programs of X

sway starts Xwayland when the first program of X connects. It took 69 and 64 MB with `xev` on it.

**Xwayland takes a new layout slower than a driver can send it**, since it runs `xkbcomp` for each. With one layout for each character of 320, a program that looks a key up 30 ms after it was pressed read other characters than were typed: 2.2 s passed until it had all, and the driver had said that they were typed after 1.3 s. With the next 24 characters in each layout it read all of them, 14 times of 14, also with one vCPU for everything.

## Not measured

- A program that locks the pointer or hides it.
- Debian's packages: it has sway in 12 and in 13. The plugin's tests run on its base.
- A VM. The plugin's test measures the same loop there beside the X screen's.
