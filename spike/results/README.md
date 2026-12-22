# Results of 2026-12-22

Every run shared the machine with other work: 12 threads (AMD Ryzen 5 9600X), 31 GiB, Linux 7.3.8, and a
1-minute load of 6 to 22, which each log gives in the line that opens a round. Both VMMs also ran at the same
time, inside a limit of 6 CPUs (transport) or 9 (screen). The medians are usable; the p99 figures are mostly the
load's. All are provisional. `summary.txt` is the median over the rounds.

| File | State |
|---|---|
| `transport.*` | Complete: 3 rounds of 15 s a case. In the unpaced shared-memory case the guest overwrites slots before the host reads them, since the prototype has no slot return; the line says how many |
| `screen.*` | Complete: 3 rounds of 15 s. Exceptions below |
| `check-restore-*` | **Do not use the copies' times or identities.** Both VMMs' checks ran together and used the same directories, so a line may be of the other VMM. The script is fixed. The suspend time and size, and the figures before the suspend, are each VMM's own |
| `check-sound-fc` | One round of 4 s, 14 to 16 marks, speaker only. "quantum 480" ran at 256 frames, as its 188 packets a second show. The microphone was not read |
| `check-screen-*` | First functional runs of 3 s |

In `screen.*`:

- `person_events=0` in Xvfb's first two rounds is the test's fault: the person's positions lay outside the window. The rounds with 478 to 480 events are valid.
- `person_events=0` in all three `xorg` rounds on Cloud Hypervisor is a fault not looked into: likely `guest/xorg.conf` names `/dev/input/event0` and `event1`, and that VM has another device before them.
- `xorg`'s loop has a floor of 51 ms. Its motion events do not. The likely cause is libinput's middle-button emulation, which holds a left click for 50 ms on a device without a middle button; `inputd.c` now declares one, and that is not tested.
- On X11 the window arrives in several damaged parts, and the time is that of the first, so X11's view figures are not those of a whole window. Sway's frames are whole.
- The accessibility tree, the camera, the microphone and the copies have no result yet. `scripts/remaining.sh` runs them.
