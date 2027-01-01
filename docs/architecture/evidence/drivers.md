# Drivers spike: screen, input and sound

The measurements behind the drivers of MICA v0.5.0 ([target.md](../target.md), [ADR 0214](../adr/0214-a-driver-is-a-plugin-that-declares-its-devices-pixels-cross-in-virtio-pmem-and-everything-else-over-vsock-and-the-host-trusts-nothing-the-guest-says-about-size-amending-adr-0118-item-13-and-adr-0122-items-8-and-14.md)), made on 2026-12-22.

**Provisional, and nothing here is built.** Measuring stopped early because the PC was needed. Screen, input, the whole loop and the path from guest to host have three rounds each. The copies of one snapshot, the accessibility tree, the microphone and the camera have no usable result.

Every run shared one PC with other work (AMD Ryzen 5 9600X, 12 threads, 31 GiB, Linux 7.3.8, a 1-minute load of 6 to 22), and both VMMs ran at once. Medians are usable; p99 is mostly the load's. Each case ran 15 seconds, three times. The test code is prototype code on the branch [`spike/drivers`](https://github.com/garamsh/mica/tree/13f0d9767223b5bcfcc681173f174ede5d2dcd79/spike), and [drivers-results.txt](./drivers-results.txt) holds the medians the tables were made from.

Marks: **[M]** measured here, **[R]** read in the source or documents of this repository (`dev` at 7c714c018228be695aa7723058712d1b5e5a6fc3), Firecracker v1.17.0 or Cloud Hypervisor v54.0, **[I]** inferred.

## Contents

- [1. Conclusion](#1-conclusion)
- [2. Guest to host path](#2-guest-to-host-path)
- [3. Screen capture](#3-screen-capture)
- [4. Input](#4-input)
- [5. Whole loop](#5-whole-loop)
- [6. Accessibility tree: not measured](#6-accessibility-tree-not-measured)
- [7. Sound](#7-sound)
- [8. Suspend, wake and copy](#8-suspend-wake-and-copy)
- [9. The driver contract](#9-the-driver-contract)
- [10. Targets for v0.5.0](#10-targets-for-v050)
- [11. Risks](#11-risks)
- [12. Still missing, and how to resume](#12-still-missing-and-how-to-resume)

## 1. Conclusion

**Pixels go through memory both sides map (a virtio-pmem device), and everything else goes over vsock.** Both work the same on Firecracker and on Cloud Hypervisor, so one design serves both.

| Driver | v0.5.0 | Firecracker 1.17 | Cloud Hypervisor 54 | Basis |
|---|---|---|---|---|
| Monitor, capture | Xvfb, with a capture program on XDamage and MIT-SHM that pushes on change. x11vnc goes | same | same | [M] |
| Monitor, transport | Ring of frame slots in virtio-pmem; a small "frame ready" message on vsock | works | works | [M] |
| Monitor, fallback and remote viewers | Damaged parts raw on vsock; H.264 when the viewer is not on the host | works | works | [M] |
| Pointer and keyboard | Events on vsock, injected with XTest | works | works | [M] |
| Person against AI | The driver decides before it injects: a person's event silences the AI for a set time | works | works | [M] |
| Speaker | PipeWire in the guest, the sink's monitor pushed on vsock | short check only | not run | [M], weak |
| Microphone | PipeWire source fed from vsock | not measured | not measured | [I] |
| Camera | PipeWire video source, frames through the same shared memory | not measured | not measured | [I] |
| Accessibility tree | A driver of its own, two sources: the browser's CDP and AT-SPI | not measured | not measured | [I] |

Why this and not something else:

- The whole loop (click → app redraws → host sees it) takes **1.2 ms at the median, against 55 to 66 ms with x11vnc** [M].
- Neither VMM has a virtio-gpu, sound or input device of its own [R]. Cloud Hypervisor can take sound or input from a vhost-user program, but Firecracker cannot snapshot a VM with vhost-user, and on Cloud Hypervisor it needs shared guest memory, which rules out the fast copy-on-write restore [R].
- A headless Wayland compositor (sway) gives whole frames without tearing, but its loop is tied to its refresh: 17 ms at 60 Hz, 6 ms at 240 Hz [M]. Keep it as a second implementation of the same driver contract.

**Before MICA v0.5.0 can use it**, this repository must add virtio-pmem and device DAX to the guest kernel, a shared-memory device to its Driver port, and driver fields to the plugin format (section 9).

## 2. Guest to host path

Latency from the guest having a frame to the host holding its own copy. Three rounds; p50 and p99 are medians of the rounds. [M]

| Frame | Path | Firecracker p50 / p99 ms | VMM CPU | Cloud Hypervisor p50 / p99 ms | VMM CPU |
|---|---|---|---|---|---|
| 1080p raw, 30 fps | vsock | 4.5 / 203 | 27 % | 6.7 / 52 | 47 % |
| 1080p raw, 60 fps | vsock | 4.3 / 78 | 54 % | 6.8 / 48 | 86 % |
| 1080p raw, 30 fps | shared memory | 1.2 / 4.3 | 4 % | 2.5 / 15 | 4 % |
| 1080p raw, 60 fps | shared memory | **1.2 / 3.8** | 5 % | **1.2 / 9.8** | 5 % |
| 1080p NV12 size (3.1 MB), 60 fps | vsock | 1.6 / 14 | 24 % | 2.1 / 27 | 35 % |
| 800×600 raw, 60 fps | vsock | 0.9 / 6.2 | 15 % | 1.9 / 19 | 24 % |
| 800×600 raw, 60 fps | shared memory | 0.40 / 2.4 | 3 % | 0.26 / 6.2 | 3 % |
| 64 KB, 60 fps | vsock | 0.09 / 0.8 | 3 % | 0.12 / 2.1 | 3 % |
| 4 KB, 60 fps | vsock | 0.05 / 0.6 | 3 % | 0.06 / 0.3 | 2 % |

- In the last, busiest round vsock did not hold 1080p30 on Firecracker (20 fps). Shared memory held its rate in every round.
- vsock at full speed moved 1.0 to 2.0 GB/s on Firecracker and 0.4 to 1.0 GB/s on Cloud Hypervisor over the rounds.
- The host's own copy of a 1080p frame costs about 0.5 ms of the shared-memory figures.

### Encoded, in software in the guest

An 800×600 window of noise-like content changing 30 times a second on a 1080p screen, from the app's change to the decoded frame. [M]

| Codec | Firecracker p50 / p99 ms | Cloud Hypervisor p50 / p99 ms | Rate |
|---|---|---|---|
| H.264 (x264 ultrafast, zerolatency) | 7.3 / 22 | 7.4 / 36 | 3.3 MB/s |
| AV1 (SVT-AV1 preset 12) | 17 / 49 | 21 / 55 | 1.9 MB/s |
| Raw damage, shared memory | 0.5 / 10 | 0.6 / 16 | 58 MB/s |

Encode only for a viewer across a network. Encoding on the host from the shared memory would spare the guest's CPU [I].

### Shared memory, by kind

| Kind | Firecracker 1.17 | Cloud Hypervisor 54 | Snapshot |
|---|---|---|---|
| virtio-pmem, guest opens `/dev/dax0.0` | works [M]; can be hot-plugged [R] | works [M]; `vm.add-pmem` [R] | supported by both; the file is reopened at the same path [R] |
| ivshmem | none [R] | experimental build feature; not in the release binary [M]; no doorbell [R] | not checked |
| virtio-fs DAX | no virtio-fs [R] | DAX option removed [R] | – |
| Generic vhost-user | block only [R] | works in principle; guest memory must be `shared=on` [R] | Firecracker refuses the snapshot; Cloud Hypervisor leaves the device's configuration to the backend and excludes on-demand restore [R] |
| vhost-user-gpu | none [R] | documented as not working [R] | – |
| Shared guest RAM | none | `shared=on` [R] | falls back to the slow full-copy restore [R] |

What to know about virtio-pmem:

- The size must suit the guest's 16 MiB alignment: 66 MiB was refused, 96 MiB worked. The guest's data starts 2 MiB into the file [M].
- The guest needs `VIRTIO_PMEM`, `LIBNVDIMM`, `DEV_DAX`, `NVDIMM_DAX` and `ZONE_DEVICE`. The shipped kernel has none of them [R].
- It must be one file per VM, on tmpfs. Firecracker warns against sharing one between VMs, and a guest can force `msync` on a disk file; Firecracker has a rate limit for that [R].

### Against a hostile guest [I, from the mechanism]

- The guest can rewrite a slot while the host reads it. The host must take sizes and positions from the vsock message, check them against the screen, and **copy the pixels before anything parses or decodes them**.
- The host never follows an offset or length stored in the shared memory.
- The file's size must never shrink, or the reader gets SIGBUS. Only the host may own the file.
- A guest that floods frames costs the host CPU. The host therefore returns slots, and a guest without a free slot replaces its waiting frame. The prototype has no slot return: at full speed thousands of frames were overwritten before the host read them [M].
- H.264 from a guest is untrusted input to a decoder. Decode it in a confined process.

## 3. Screen capture

An 800×600 window changing 30 times a second, from the app's change to the host's copy. [M]

| Stack | Path | Firecracker p50 / p99 ms | Cloud Hypervisor p50 / p99 ms |
|---|---|---|---|
| Xvfb + x11vnc (today) | VNC | 43 / 85 | 45 / 235 |
| Xvfb + XDamage + MIT-SHM | vsock | 33 / 88 (quietest round 1.0 / 54) | 17 / 97 (quietest 2.5 / 31) |
| Xvfb + XDamage + MIT-SHM | shared memory | **0.5 / 10** | **0.6 / 16** |
| Xorg with the dummy driver | shared memory | 0.4 / 0.9 | 0.4 / 5.1 |
| sway at 60 Hz, `ext-image-copy-capture-v1` | shared memory | 1.4 / 5.9 | 1.2 / 11 |
| sway at 240 Hz | shared memory | 1.0 / 3.2 | 1.0 / 15 |

- **X11's figures are for the first part of the window.** X reports a large redraw as several damaged parts (60 to 100 a second here for 30 redraws). Sway's figures are for whole frames. So X11's advantage in this table is smaller than it looks.
- The first picture right after a wait can cost up to one refresh in sway; the loop figures below show that.
- vsock suffers most from load because every byte is copied by the VMM's own thread.
- sway needs wlroots 0.20 as tested. Debian 13 ships sway 1.10.1 with wlroots 0.18.2 [M], which is believed to have only the older wlr-screencopy protocol [I].

## 4. Input

Host to the app's own event, pointer moves at 100 Hz. [M]

| Way | Firecracker p50 / p99 ms | Cloud Hypervisor p50 / p99 ms | Needs |
|---|---|---|---|
| VNC into Xvfb (today) | 3.3 / 29 | 2.5 / 22 | – |
| XTest into Xvfb | **0.22 / 3.0** | **0.20 / 5.3** | nothing new |
| uinput into Xorg (libinput) | 1.1 / 16 | 0.17 / 11 | `INPUT_UINPUT` in the kernel, udev in the guest |
| wlroots virtual pointer into sway | 0.15 / 1.4 | 0.28 / 6.6 | sway |

The differences between the three new ways are within the load's noise. Choose XTest with Xvfb, because Xvfb does not read kernel input devices.

- **Not measured: libei and virtio-input.** wlroots, which sway is built on, has no libei server that is known of [I]. virtio-input exists on neither VMM itself [R]. Neither would change the choice.
- The keyboard goes the same way as the pointer; only pointer events were timed.

**A person and an AI on one pointer.** Each has its own connection, so the driver knows the actor. With a 500 ms hold, in 11 valid rounds of 8 takeovers, **no AI event reached the app while the person was active**; the person's first event took 0.1 to 0.4 ms at the median on sway and on Xorg (Firecracker), and 0.8 and 4.6 ms in Xvfb's two valid rounds. The AI returned after 502 to 511 ms. [M]

The other seven rounds do not count. In four of Xvfb's, the test sent the person outside the window. In all three of Xorg's on Cloud Hypervisor, the person's events never reached the app; the likely cause is that the test's Xorg settings name input devices by number and that VM has one more [I]. This is one more reason to choose XTest, which needs no such devices.

In the product this decision belongs on the host, not in the guest, because the AI may be root in the guest. The node API already reads the caller's actor from its token ([ADR 0203](../adr/0203-the-node-api-reads-the-outermost-act-of-a-callers-token-as-its-actor-and-logs-the-caller-and-actor-of-every-allowed-call-amending-adr-0125-item-2.md)) [R].

## 5. Whole loop

Host clicks → app gets it and redraws → host sees the new pixels. [M]

| Stack | Firecracker p50 / p99 ms | Cloud Hypervisor p50 / p99 ms |
|---|---|---|
| Xvfb + x11vnc (today) | 55 / 134 | 66 / 141 |
| Xvfb, new driver, shared memory | **1.2 / 11** | **1.2 / 8.4** |
| sway 60 Hz | 17 / 25 | 17 / 31 |
| sway 240 Hz | 5.9 / 17 | 6.5 / 26 |
| Xorg + uinput | 51 / 78 | 51 / 57 |

Xorg's 51 ms is a fixed delay on clicks, not on moves. The likely cause is libinput holding a left click for 50 ms to emulate a middle button, since the test device had none [I]. The test device is changed; the case must be run again.

## 6. Accessibility tree: not measured

Measured on 2026-12-31 in [elements.md](./elements.md), after which the design below was not taken.

The test is written (a saved Wikipedia article in Chromium, first tree and update events, over CDP and AT-SPI) but never ran. Provisional design [I]:

- A driver of its own, off by default, since it makes every app do extra work.
- It sends one full tree, then changes, each node with a stable id and its rectangle on the screen, so an AI can click what it names.
- CDP for the browser, AT-SPI for other apps. Opening CDP lets its user control the whole browser, so the driver holds that connection and passes on the tree only.

## 7. Sound

### The spike's short check

One round of 4 seconds on Firecracker, 14 to 16 marks. [M, weak]

| Period in the guest | App → host p50 / worst ms |
|---|---|
| 128 frames (2.7 ms) | 2.7 / 5.2 |
| 256 frames (5.3 ms) | 5.4 / 5.4 |

About one period, as expected. The microphone path was connected but its latency was not read. No kernel sound driver is needed for PipeWire's virtual devices [M].

### The sound plugin in CI

Measured [M] on 2026-12-31 at ab193be20493406e7c81425acae7479ecebfc9ac, in the job [164274629386](https://github.com/garamsh/mica/actions/runs/53051461948/job/164274629386) on GitHub's runner (ubuntu-24.04, image 20261129.29.1), by `make test-sound-plugin`, which logs them again. Each value is of 500 marked samples in one run; FC is Firecracker and CH Cloud Hypervisor. The program in the VM is one of PulseAudio's, served by PipeWire. Times are p50 / p99 in ms.

From the program in a VM of 2 vCPUs to a client on the host that speaks the Driver contract over vsock, and back (`e2e/plugins/sound_test.go`):

| | Debian 12, FC | Debian 12, CH | Ubuntu 24.04, FC | Ubuntu 24.04, CH |
|---|---|---|---|---|
| The program plays until the host has it | 13.4 / 13.5 | 10.9 / 13.6 | 10.8 / 13.5 | 10.9 / 13.5 |
| The host speaks until the program has it | 5.7 / 7.3 | 5.6 / 7.2 | 6.0 / 7.3 | 6.4 / 7.3 |

In each of the four, 8.0 ms of the first row is what the sound server keeps for the program.

From the program to the client of a session that the node agent serves, and back, in a Debian 12 VM of 1 vCPU and 1 GiB (`host/internal/node/sound_e2e_test.go`). The client is on the same machine, by the node's Unix socket or by a WebSocket:

| | socket, FC | socket, CH | WebSocket, FC | WebSocket, CH |
|---|---|---|---|---|
| The program plays until the client has it | 11.0 / 13.7 | 11.1 / 13.9 | 13.3 / 13.7 | 13.2 / 14.0 |
| The client speaks until the program has it | 6.3 / 9.4 | 5.5 / 6.6 | 5.3 / 6.4 | 5.7 / 7.4 |

No network lies between, and the runner is itself a virtual machine; a quiet machine's numbers are garamsh/mica#1358's.

## 8. Suspend, wake and copy

Pausing and stepping guest time was dropped from the question.

**Measured, one time each, 512 MiB VM with the drivers on:** pause and snapshot took 327 ms on Firecracker and 106 ms on Cloud Hypervisor, 513 MiB on disk. [M]

**Seen but not usable as numbers:** restored VMs streamed the screen again without restarting anything in the guest, with 1 and 2 copies at once. The two checks shared directories, so a time cannot be tied to a VMM. The script is fixed. **1, 4 and 8 copies are still to be measured.**

What the host must do at a wake:

1. Make a new, empty shared file of the same size at the recorded path. The pixels in it are not part of the snapshot [I]. MICA's fixed paths inside each VMM's root already allow one file per copy [R].
2. Connect to the drivers again. Firecracker resets every vsock connection and keeps the listeners [R].
3. Ask for a whole frame first; damage alone would leave the picture incomplete.
4. Release all keys and buttons, and clear the person's hold.

What must be unique in each copy:

| What | Today's code [R] | Missing |
|---|---|---|
| Kernel randomness | both VMMs change the generation ID; `CatchUp` adds 32 to 256 fresh bytes and reseeds | a short window before `CatchUp` |
| Randomness inside programs | not touched | browsers and servers started before the snapshot share state; take the snapshot before they start, or restart them |
| Hostname, `/etc/machine-id` | replaced only when the restore gives a hostname | programs that already read them; D-Bus |
| Boot ID | – | appeared unchanged after a restore [M, from the mixed-up check] |
| Wall clock | set by `CatchUp` | – |
| Address, tap | new for each Machine | – |
| Attached disks | a snapshot with attached disks restores one Machine at a time | copies of those disks |
| Shared memory, driver sessions | do not exist yet | one file and new session ids per copy |

Speed of copies: MICA's Firecracker restore already loads memory lazily where the node allows it. Its Cloud Hypervisor restore does not set `memory_restore_mode`, so it copies all memory [R]. `copyonwrite` lets copies share the snapshot's pages, and it requires that guest RAM is **not** `shared=on` [R]. That is one more reason for virtio-pmem over vhost-user.

## 9. The driver contract

What the guest kernel, the Driver port and the plugin format need first is here and in section 1. The plugin format is enough to deliver a driver's files, and not enough to describe a driver. [R]

| Need | Today | Change |
|---|---|---|
| Say it is a driver | name, version, services, `listens`, `requires` | `drivers`: a list of `{kind, contract version, streams}` |
| Settings per computer | options are fixed at build; the node agent does not read `options` from the annotation | settings with a schema, given to the driver when it starts and changeable while it runs |
| Streams | `listens` is only a readiness check | per stream: direction, format, vsock port or shared memory, and what happens when the reader is slow |
| Shared memory | none | `requires.sharedMemoryBytes`, a Driver capability `shared-memory`, and a host-made file per Machine. Hot-plug avoids a restart |
| Restart after a crash | the agent does not restart a service that ends | restart with a limit, and a state the host can read |
| Rights | services run as root | an own user; only the input and capture rights it needs |
| Reaching it | HTTP or WebSocket to an exposed port | a node API call per driver kind that opens the stream over vsock, with its own actions, such as `sandbox.screen.read` and `sandbox.input.write` |
| Same host, no copying | none | pass a read-only descriptor of the frames over a Unix socket |
| Being chosen | plugin annotation, on or off | the same annotation; at most one driver of each exclusive kind |

Rules the contract should fix from the first version:

- **Order and priority.** Actions are numbered and applied in order. Stop has its own channel, so a queue cannot delay it.
- **Latest only for video.** A slow reader skips frames and is told how many. Sound and actions are never skipped silently.
- **Every message carries** a sequence number, the guest's time and the session. An action's answer names the first frame after it, so the AI knows which picture shows its effect.
- **Unknown fields and kinds are ignored**, so camera, touch or phone sensors can be added later.
- **A third party's driver** passes one conformance test per kind. The prototypes on the branch show what each test must check.

With all drivers off nothing is started and no shared memory is made, so the computer behaves as today.

## 10. Targets for v0.5.0

Same host, 1080p, idle machine. [I]

| Path | p50 | p99 | Why |
|---|---|---|---|
| Pixel change → host has it | 2 ms | 10 ms | 0.5 / 10 to 16 measured under load |
| Host → app's input event | 0.5 ms | 5 ms | 0.2 / 3 to 5 measured under load |
| Whole loop | 3 ms | 15 ms | 1.2 / 8 to 11 measured under load |
| Loop with H.264 | 15 ms | 40 ms | 7.3 / 22 to 36 one way |
| Speaker | 6 ms | 15 ms | one period of 256 frames, short check |
| First whole frame after a wake | 200 ms | 500 ms | a guess until section 8 is measured |

These are targets for the driver alone. A node API or a network in between adds its own time, which was not measured.

## 11. Risks

- **p99 is not known.** On a quiet machine it may be far better; on a full node it may look like these figures or worse.
- **Tearing on X11.** A reader can get half of a redraw. The driver should gather the parts of one redraw before it sends; that adds some delay, not measured.
- **Bigger guest kernel.** virtio-pmem and DAX add code to every VM's kernel.
- **Memory accounting.** Frame slots are extra memory per VM: 96 MiB as tested, less with fewer slots. They must count against the VM.
- **Tests ran without MICA's confinement**, its guest agent and its network. The supervisor must allow the new file.
- **Guest versions differ.** The guest was Arch with new versions; the display plugin installs Debian's or Ubuntu's.

## 12. Still missing, and how to resume

| Missing | Section |
|---|---|
| 1, 4 and 8 copies; first frame after a wake, per VMM | 8 |
| Quiet-machine repeat of transport, screen, input and loop | 2 to 5 |
| Xorg's clicks with the changed device; takeover on Xvfb, and on Xorg on Cloud Hypervisor | 4, 5 |
| Camera; libei; keyboard timing | not written |

The test code is in the directory `spike/` of the branch `spike/drivers` at 13f0d9767223b5bcfcc681173f174ede5d2dcd79, never to be merged. The branch holds no raw log: its `spike/results/` holds only `summary.txt` and a `README.md` that says which log can be trusted for what. The sound and suspend lines at the end of [drivers-results.txt](./drivers-results.txt) were copied from logs that are not in any repository.

The scratch directory holds everything that is built: the two VMMs, the guest kernel, the guest's disks and the host programs. Where it is gone, build it again, from `spike/`. It needs `/dev/kvm`, Docker (only to make the guest's root), `bwrap`, `mkfs.ext4` with tar input (e2fsprogs 1.47.1 or later), a C compiler and libavcodec, and no root.

```sh
export W=$(mktemp -d -p /var/tmp); mkdir -p $W/bin $W/run
../tooling/firecracker/fetch.sh $W/fc                       # Firecracker v1.17.0
../tooling/cloud-hypervisor/fetch.sh $W/chd && cp $W/chd/cloud-hypervisor $W/bin/ch
# kernel: unpack the version of image/pkgs/kernel/pin.env into $W/linux, then
make -C $W/linux O=$W/kobj tinyconfig
(cd $W/linux && scripts/kconfig/merge_config.sh -m -O $W/kobj $W/kobj/.config \
  $OLDPWD/../image/pkgs/kernel/guest-naru/naru.config $OLDPWD/guest/kernel.config)
make -C $W/linux O=$W/kobj olddefconfig && make -C $W/linux O=$W/kobj -j8 vmlinux
docker buildx build --output type=tar,dest=$W/rootfs.tar guest
curl -o $W/page.html https://en.wikipedia.org/wiki/Virtual_machine   # the page of the accessibility test
scripts/build-guest.sh root
gcc -O2 -w -o $W/bin/host src/host.c -lavcodec -lavutil -lswscale -lm -lpthread
gcc -O2 -w -o $W/bin/haudio src/haudio.c -lm -lpthread
```

Then finish the missing runs. The script runs what is missing first and the quiet-machine repeat after it; where a machine limits heavy jobs, put the limiter's command in `RUN`.

```sh
W=<scratch> scripts/remaining.sh
scripts/summary.py results/*.log
```

To repeat one finished measurement:

```sh
W=<scratch> scripts/transport.sh                                          # section 2
W=<scratch> CODECS="h264 av1" scripts/screen.sh fc 15 3 xvfb xorg sway sway240   # sections 2 to 5; also ch
```
