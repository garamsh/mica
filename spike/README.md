# Driver spike

Test code for the question "how should the monitor, pointer, keyboard, speaker, microphone, camera and
accessibility tree of a computer be drivers". It is a spike: it is not product code, it follows none of the
repository's conventions, and this branch is never merged.

## What is here

| Path | What it is |
|---|---|
| `guest/kernel.config` | Options added to `image/pkgs/kernel/guest-naru/naru.config`: uinput, virtio-pmem and device DAX, virtio-gpu, virtio-input, virtio-snd |
| `guest/Dockerfile`, `guest/init` | The guest: Arch with every candidate stack; an init that gives a shell on vsock port 5001 |
| `guest/desk.sh` | Starts one screen stack: `xvfb` (today's plugin, with x11vnc beside), `xorg` (dummy driver, evdev), `sway`, `sway240` |
| `src/xcap.c`, `src/wlcap.c` | Screen driver prototypes: XDamage with MIT-SHM, and `ext-image-copy-capture-v1` |
| `src/inputd.c` | Input driver prototype: XTest, uinput or the wlroots virtual pointer, one connection per actor |
| `src/xapp.c`, `src/wlapp.c` | The app under test: writes the time as black and white cells into its window, logs the input it gets |
| `src/audio.c`, `src/haudio.c` | Speaker and microphone prototypes on PipeWire, and their host side |
| `src/gtool.c`, `src/host.c` | Clock sync and transport source; the host side of every measurement, with a VNC client |
| `scripts/` | One script a question; `summary.py` turns their logs into medians |
| `results/` | The raw logs the report was written from |

## Method

The guest's and the host's `CLOCK_MONOTONIC_RAW` are compared by 3,000 pings over vsock before each case; the
offset is taken from the fastest ping, which bounds its error to half that round trip (0.010 to 0.020 ms).
A latency is measured from the time the app writes into its own pixels, read back out of the received
frame, so capture, transport and the host's copy into its frame buffer are all in it. The time is at the top
of the window: for a frame larger than one X request, the figure is for the first part that arrives.

## To repeat

It needs `/dev/kvm`, Docker (only to make the guest's root), `bwrap`, `mkfs.ext4` with tar input
(e2fsprogs 1.47.1 or later), a C compiler and libavcodec. No root.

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

scripts/transport.sh                                         # 1: $W/transport.fc, $W/transport.ch
CODECS="h264 av1" scripts/screen.sh fc 15 3 xvfb xorg sway sway240   # 2, 3, 4; also ch
scripts/a11y.sh fc 3                                         # 5
scripts/sound.sh fc 15 3                                     # 6; also ch
scripts/restore.sh fc xvfb 3 1 4 8                           # 7; also ch, and sway
scripts/summary.py results/*.log

scripts/remaining.sh                                         # only what results/README.md lists as missing
```
