# A workspace with sound

How to turn the `sound` plugin on: a speaker that a client hears and a microphone that it speaks into, for the programs of a workspace VM, which has no sound hardware. The Feature is `plugins/sound/`. A client hears and speaks in a session with the computer ([computer-sessions.md](./computer-sessions.md)).

## What runs in the VM

- `mica-sound-speaker` and `mica-sound-microphone` — the [drivers](../architecture/device-driver.md) of the two devices, on the vsock ports 1104 and 1105, which only the VM's host reaches. The Guest Agent runs each while its device is on.
- The sound server, which the first driver starts and which ends with the last: PipeWire with the sink `mica-speaker` and the source `mica-microphone`, and WirePlumber, which connects programs to them, both as the user 61100, which nothing else is. With neither device on nothing runs. When a part of it ends, the drivers end too, and the Guest Agent starts them again with a new server.

A program plays and records by PulseAudio's protocol, by ALSA or by PipeWire's own: `PULSE_SERVER` and `PIPEWIRE_RUNTIME_DIR` in the plugin's environment name the server's sockets in `/run/mica-sound`, and the two devices are its defaults. The sockets are there once the server connects programs to both devices. While neither device is on, a program finds no sound server, as on a machine without sound, and one that was playing when the last was turned off loses it.

A VM that stands still for tens of milliseconds, as on a host with too little processor time, loses a little sound each way: PipeWire drops a few milliseconds of what it moves as it catches up. The microphone counts what was dropped so as heard.

The base must be Debian 12 or Ubuntu 24.04: the Feature installs their `pipewire`, `pipewire-alsa` and `wireplumber`, and its configuration is for their WirePlumber 0.4. It does not install on a base with another. It adds about 40 MB to a base that has none of them.

## Building

`make device-driver` builds the drivers' program into the Feature, which does not install without it. The services are named at the build:

```sh
make device-driver
mica plugin build ./plugins/sound --base <image>@sha256:<digest> --output ./out \
  --runtime /run/mica/micad.sock --egress-control /run/mica-build/sluice.sock --egress-listen 10.77.255.1 \
  --service /usr/local/bin/mica-sound-speaker --service /usr/local/bin/mica-sound-microphone
mica plugin push ./out <repository>/sound --sign-key cosign.key
```

The Feature downloads packages, so the builder VM needs an egress gateway, which the two `--egress` flags name ([install.md](./install.md) §Give its Machines a way out).

`IDS=sound make test-plugins` installs the Feature in containers of both bases and starts its sound server; it needs docker and the network. `make test-sound-plugin` starts the built plugin in a VM of a micad, where its drivers have to pass the Driver contract's suite and a program plays and records with them; its log has the delay each way and the memory, and `.github/workflows/plugins.yml` runs it.
