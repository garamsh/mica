# A workspace with a screen of Wayland

How to turn the `wayland` plugin on: the screen, the pointer and the keyboard of the `display` plugin ([display.md](./display.md)) on a Wayland compositor, for programs that run on Wayland. A client sees and uses it in a session with the computer ([computer-sessions.md](./computer-sessions.md)), by the same contract. The Feature is `plugins/wayland/`. `display` is the one a workspace takes unless it needs Wayland, and a release publishes no `wayland`: it is built from the tree ([ADR 0259](../architecture/adr/0259-the-screen-drivers-run-a-second-time-on-sway-over-the-protocols-of-wlroots-and-a-picture-is-whole-when-the-compositor-says-so.md)).

**A workspace has one of the two.** A computer has one driver of each device, so with both in its list the devices of the later one stay off and its status says `DeviceRefused`, with the plugin that has them. Programs would still find the later one's screen in their environment, which nobody sees.

## What runs in the VM

- `mica-wayland-screen` — sway, with a picture in memory at the plugin's `resolution` (`1280x800` by default), no monitor, no input device and no GPU. The Guest Agent starts it again when it ends. All that used the screen has ended with it.
- Xwayland, the server for programs of X, which sway starts when the first of them connects. It ends some seconds after the last one did.
- `mica-wayland-monitor`, `mica-wayland-pointer` and `mica-wayland-keyboard` — the [drivers](../architecture/device-driver.md) of the screen, its pointer and its keyboard, on the vsock ports 1101 to 1103, which only the VM's host reaches. The Guest Agent runs each while its device is on. The monitor's memory holds a picture of up to 8294400 bytes, 1920x1080.

None of them runs as root: they are the user 61101, which nothing else is. Any program of the VM may use the screen, as it may that of `display`. sway's control socket, which starts programs, is for that user alone.

`WAYLAND_DISPLAY`, `DISPLAY=:0` and `XDG_SESSION_TYPE=wayland` are in the plugin's environment, so a program that a shell starts opens on the screen, and a toolkit that knows both takes Wayland.

The base must be Debian 12 or Ubuntu 24.04: the Feature installs their `sway` and `xwayland`.

## What differs from the display plugin

- **Windows:** each has the whole screen below a row of titles, about 25 pixels high, and a click on a title brings its window up. A dialog lies over its window. The screen has no window manager that moves or resizes windows with the pointer.
- **VNC:** there is no VNC server and nothing listens on a TCP port. A client sees the screen in a session.
- **Depth:** the picture has 24 bits of colour, and there is no option for another.
- **Elements:** the driver of the `elements` plugin ([elements.md](./elements.md)) reads the screen of `display`, and not this one.

## Delay and memory

A click takes as long to show as on `display`, and about one in a hundred takes a refresh of the screen more. The screen takes less memory, until a program of X runs on it. Measured by `make test-display-plugin` and `make test-wayland-plugin` in one run on a shared runner, in a VM of Firecracker and one of Cloud Hypervisor, from the lowest to the highest:

| | `display` | `wayland` |
|---|---|---|
| From a click until the client has the picture, the median of 200 | 17.2 to 17.3 ms | 16.8 to 17.2 ms |
| The same, 99 of 100 | 17.9 to 19.0 ms | 18.7 to 34.6 ms |
| From a wake until the client has the first picture, the median of 10 | 127 to 163 ms | 149 to 165 ms |
| Memory of the screen and its drivers on Debian 12 | 80 to 86 MiB, and 44 to 45 MiB for VNC | 20 to 21 MiB |
| On Ubuntu 24.04 | 35 to 36 MiB, and 45 to 46 MiB for VNC | 21 to 22 MiB |
| With a program of X on the screen, without the program | the same | 99 to 106 MiB |
| Processor in 10 s with no client | none | 0 to 20 ms |
| From the end of the screen's server until the screen is back | at most 1.08 s | at most 0.82 s |

## Programs that do not run

Programs for X run through Xwayland, those with OpenGL too, which Mesa draws on the processor. What fails is what uses the screen as a whole rather than a window of its own, because a program of X sees no window of Wayland and not the picture either:

| Program for X | What happens | Instead |
|---|---|---|
| Screenshots and recordings: `scrot`, `import`, `ffmpeg -f x11grab` | A black picture, or an error | A program of wlroots' protocols, such as `grim` or `wf-recorder` |
| `x11vnc` | Shows black | The session, or `wayvnc` |
| `xdotool`, `xte` and others that type and click with XTest | They reach windows of X and no others. The pointer on the screen does not move | The session, or `wtype` |
| Window managers and panels for X | sway manages the windows already | None |

While a program locks the pointer or keeps it within its window, as games do, the place that the driver answers is the one it sent the pointer to, and not the one the pointer has.

Tried in an Ubuntu 24.04 container with the plugin's configuration: windows of GTK 3, GTK 4, Qt 6 and foot on Wayland, and of Qt 6, Tk, xterm and `glxgears` on Xwayland, and the tools of the table but `wf-recorder`, `wayvnc`, `xte` and the window managers.

## Building

`make device-driver` builds the drivers' program into the Feature, which does not install without it. The services are named at the build, in their order:

```sh
make device-driver
mica plugin build ./plugins/wayland --base <image>@sha256:<digest> --output ./out \
  --runtime /run/mica/light/micad.sock --option resolution=1920x1080 \
  --service /usr/local/bin/mica-wayland-screen --service /usr/local/bin/mica-wayland-monitor \
  --service /usr/local/bin/mica-wayland-pointer --service /usr/local/bin/mica-wayland-keyboard
mica plugin push ./out <repository>/wayland --sign-key cosign.key
```

`IDS=wayland make test-plugins` installs the Feature in containers of both bases and starts its screen and Xwayland; it needs docker and the network. `make test-wayland-plugin` starts the built plugin in a VM of a micad, where its drivers have to pass the suites that those of `display` pass; its log has the delay and the memory, and `.github/workflows/plugins.yml` runs it.
