# A workspace with a screen

How to turn the `display` plugin on: a virtual screen, a VNC server and websockify in the workspace VM, baked into a template snapshot so a new workspace shows its screen without booting ([ADR 0122](../architecture/adr/0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) items 7 and 8). The Feature is `plugins/display/`. The same screen for programs of Wayland is [wayland.md](./wayland.md).

## What runs in the VM

- `mica-display-screen` — Xvfb, the screen `:1`, at the plugin's `resolution` (`1280x800` by default) and `depth` (`24` or `16`).
- `mica-display-wm` — Openbox on `:1`.
- `mica-display-vnc` — x11vnc of `:1` on `127.0.0.1:5900` only, with no password.
- `mica-display-web` — websockify on port 6080, passing each WebSocket to the VNC server.
- `mica-display-monitor`, `mica-display-pointer` and `mica-display-keyboard` — the [drivers](../architecture/device-driver.md) of the same screen, its pointer and its keyboard, on the vsock ports 1101 to 1103, which only the VM's host reaches. They wait for a host and do nothing until one opens them. A node that does not know them starts them as any service. The monitor's memory holds a picture of up to 8294400 bytes, 1920x1080, and it needs the depth `24`: with a larger screen or the depth `16` the driver refuses or ends, and the VNC server goes on.

The Guest Agent starts them in that order; the window manager and the VNC server wait up to 30 seconds for the screen. `DISPLAY=:1` is in the plugin's environment, so a program a shell starts opens on the screen. The VNC server has no password because only websockify reaches it, and only the node API's port proxy, which authorizes the caller, reaches websockify.

The Guest Agent starts the screen, the window manager, the VNC server and the three drivers again when they end, however they ended ([ADR 0249](../architecture/adr/0249-a-plugin-says-by-a-services-name-whether-it-is-started-again-no-on-failure-or-always-a-drivers-always-unless-it-says-amending-adr-0122-item-4.md)). When the screen ended, so do all that use it, and each comes back on the new screen, which is empty: a program that was open on the old one is gone. websockify needs no screen and is not started again.

The base must be Debian or Ubuntu: the Feature installs their `xvfb`, `openbox`, `x11vnc` and `websockify` packages.

## Building

`make device-driver` builds the drivers' program into the Feature, which does not install without it. The services are named at the build, in their order, with the ports they listen on, which a template snapshot waits for:

```sh
make device-driver
mica plugin build ./plugins/display --base <image>@sha256:<digest> --output ./out \
  --runtime /run/mica/micad.sock --egress-control /run/mica-build/sluice.sock --egress-listen 10.77.255.1 \
  --option resolution=1920x1080 \
  --service /usr/local/bin/mica-display-screen --service /usr/local/bin/mica-display-wm \
  --service /usr/local/bin/mica-display-vnc --service /usr/local/bin/mica-display-web \
  --service /usr/local/bin/mica-display-monitor --service /usr/local/bin/mica-display-pointer --service /usr/local/bin/mica-display-keyboard \
  --listen tcp:5900 --listen tcp:6080
mica plugin push ./out <repository>/display --sign-key cosign.key
```

The Feature downloads packages, so the builder VM needs an egress gateway, which the two `--egress` flags name ([install.md](./install.md) §Give its Machines a way out).

`make test-display` installs the Feature in a Debian container and reads the VNC server's version over websockify; it needs docker and the network. `make test-display-plugin` starts the built plugin in a VM of a micad and has its drivers answer; `.github/workflows/plugins.yml` runs it.

## Turning it on

The template lists the plugin and prebakes it, so its snapshot is taken once ports 5900 and 6080 listen, and a restored workspace accepts a viewer at once ([ADR 0208](../architecture/adr/0208-a-template-snapshot-waits-up-to-a-minute-for-the-addresses-its-baked-plugins-declare-to-listen-amending-adr-0184-item-8.md)):

```yaml
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxTemplate
metadata:
  name: desktop
  namespace: bots
  annotations:
    sandbox.garam.sh/template-snapshot: "true"
    sandbox.garam.sh/plugins: '[{"name": "display", "ref": "<repository>/display@sha256:<digest>"}]'
    sandbox.garam.sh/prebake: '[["display"]]'
spec:
  podTemplate:
    spec:
      runtimeClassName: mica-light
      containers:
        - name: workspace
          image: <base image>@sha256:<digest>
```

When a port does not listen within a minute, the snapshot is taken all the same and the node agent logs `a template snapshot is taken before its plugins' services listen`, with the missing ports, or that the guest's socket tables could not be read. The `display` plugin of version 1.0.0, built without `--listen`, is not waited for: its first connections after a restore can be refused for some seconds. Name the digest of version 1.0.1 or later in the template to change that.

A Sandbox is made from the template through a warm pool: a `SandboxClaim` names a pool in `warmPoolRef`, which is required, and the pool names the template in `sandboxTemplateRef`:

```yaml
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxWarmPool
metadata:
  name: desktop
  namespace: bots
spec:
  replicas: 1
  sandboxTemplateRef:
    name: desktop
---
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: desktop-1
  namespace: bots
spec:
  warmPoolRef:
    name: desktop
```

The claim's `status.sandbox.name` is the Sandbox's name, `<name>` below. A Sandbox of the template restores from that snapshot. The caller exposes port 6080 through the node API and connects a VNC client that speaks WebSocket, such as noVNC, to the port's proxy:

```sh
curl -X PUT https://<node API>/v1/namespaces/bots/sandboxes/<name>/ports/6080
# wss://<node API>/v1/namespaces/bots/sandboxes/<name>/ports/6080/proxy/
```
