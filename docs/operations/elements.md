# A workspace whose screen a client reads as buttons and text

How to turn the `elements` plugin on: the buttons, the fields and the text that the screen of a workspace VM shows, each with its place, for a client that would otherwise find them in the picture. The Feature is `plugins/elements/`, and the screen is the one of the `display` plugin ([display.md](./display.md)). A client reads them and presses them in a session with the computer ([computer-sessions.md](./computer-sessions.md)).

## What runs in the VM

- `mica-elements` — the [driver](../architecture/device-driver.md) of the elements, on the vsock port 1106, which only the VM's host reaches. The Guest Agent runs it while its device is on.
- The accessibility bus, which the driver starts: D-Bus's daemon and the registry of AT-SPI, apart from any D-Bus session of the workspace, both as the user `daemon` of the base. It goes on for about 5 seconds after the driver ended, so that a driver that is started again finds the programs that were on it. With the device off nothing runs.

**A program is in the tree when it was started with the plugin's environment while the device was on.** `AT_SPI_BUS_ADDRESS` names the bus, and `GNOME_ACCESSIBILITY=1` has Chrome join it. A program that was started before is there once it is started again. Any program of the VM may use the bus, as any may use the screen.

| Program | What is known of it |
|---|---|
| Chrome, Firefox | The page as well as the window. Chrome takes no new value for a field this way: focus the field and type. |
| GTK 3 | A field, a button and a scrollbar are read and used. |
| GTK 4 | The same, but it takes no focus this way, and a check box has nothing to press. Places are a few pixels off, by an element's border and padding. It is found by its window's size and title. |
| One that offers nothing over AT-SPI | One element or none. |

The base must be Debian or Ubuntu: the Feature installs their `dbus-daemon`, `dbus-bin` and `at-spi2-core`.

## Building

`make device-driver` builds the driver's program into the Feature, which does not install without it. The service is named at the build:

```sh
make device-driver
mica plugin build ./plugins/elements --base <image>@sha256:<digest> --output ./out \
  --runtime /run/mica/micad.sock --egress-control /run/mica-build/sluice.sock --egress-listen 10.77.255.1 \
  --service /usr/local/bin/mica-elements
mica plugin push ./out <repository>/elements --sign-key cosign.key
```

The Feature downloads packages, so the builder VM needs an egress gateway, which the two `--egress` flags name ([install.md](./install.md) §Give its Machines a way out).

`IDS=elements make test-plugins` installs the Feature in containers of both bases and starts its bus; it needs docker and the network. `make test-elements-plugin` starts the built plugin beside a built `display` in a VM of a micad, where its driver has to pass the Driver contract's suite on a window of GTK and press its button; its log has the time of a reading and the memory, and `.github/workflows/plugins.yml` runs it. `make test-desk-plugins` turns the display, the sound and the elements plugin on in one VM and uses them through a session.
