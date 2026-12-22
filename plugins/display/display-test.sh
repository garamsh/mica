#!/usr/bin/env bash
# display-test.sh installs the display Feature for real in a container of a Debian or Ubuntu base
# ($1, debian:bookworm by default) with the base's packages from the network, as root as a build
# runs it, and starts its four services in the order the plugin names them, as the Guest Agent
# does. It checks that the install wrote nothing outside /usr, /opt and /etc but the trees a build
# drops, compared as mvmctl plugin build compares them (ADR 0152 item 3), so a build would not
# refuse it; that a WebSocket client of port 6080 gets the VNC server's RFB version string; and
# that the VNC port answers on the loopback only. It needs docker and the network, so make test
# does not run it: make test-display does.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
base=${1:-debian:bookworm}
command -v docker >/dev/null || { echo "display-test: docker is not installed" >&2; exit 1; }

docker run --rm -i -v "$here:/feature:ro" "$base" bash -s <<'IN'
set -euo pipefail
fail() { echo "display-test: $*" >&2; exit 1; }

# Every entry outside what a build keeps or drops: a directory by its type, mode and owner, anything
# else by its size and time too, as the build's two snapshots compare.
entries() {
  find / -xdev \( -path /proc -o -path /sys -o -path /dev -o -path /feature -o -path /usr -o -path /opt \
    -o -path /etc -o -path /tmp -o -path /run -o -path /var/tmp -o -path /var/run -o -path /var/cache \
    -o -path /var/log -o -path /var/lib/apt -o -path /var/lib/dpkg \) -prune -o \
    \( -type d -printf '%p d %m %u %g\n' \) -o -printf '%p %y %m %u %g %s %T@ %l\n' | LC_ALL=C sort
}
entries >/tmp/before
(cd /feature && RESOLUTION=1024x768 DEPTH=24 ./install.sh) >/tmp/install.log 2>&1 || { tail -40 /tmp/install.log; fail "install.sh failed"; }
entries >/tmp/after
diff /tmp/before /tmp/after || fail "the install wrote outside /usr, /opt and /etc and the trees a build drops"

for service in screen wm vnc web; do
  "/usr/local/bin/mvmd-display-$service" >"/tmp/$service.log" 2>&1 &
done

python3 -I - <<'PY' || { tail -n 5 /tmp/*.log; fail "no RFB version string over websockify"; }
import base64, os, socket, sys, time

def handshake(host, port):
    s = socket.create_connection((host, port), timeout=5)
    key = base64.b64encode(os.urandom(16)).decode()
    s.sendall((f"GET / HTTP/1.1\r\nHost: {host}:{port}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"
               f"Sec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n"
               "Sec-WebSocket-Protocol: binary\r\n\r\n").encode())
    data = b""
    while b"\r\n\r\n" not in data:
        chunk = s.recv(4096)
        if not chunk:
            raise OSError("closed during the upgrade")
        data += chunk
    head, _, rest = data.partition(b"\r\n\r\n")
    if not head.startswith(b"HTTP/1.1 101"):
        raise OSError(head.decode(errors="replace").splitlines()[0])
    # One unmasked binary frame of at most 125 bytes carries the server's version.
    while len(rest) < 2 or len(rest) < 2 + (rest[1] & 0x7F):
        chunk = s.recv(4096)
        if not chunk:
            raise OSError("closed before the first frame")
        rest += chunk
    return rest[2:2 + (rest[1] & 0x7F)]

deadline = time.time() + 30
while True:
    try:
        version = handshake("127.0.0.1", 6080)
        break
    except OSError as e:
        if time.time() > deadline:
            sys.exit(f"websockify: {e}")
        time.sleep(0.5)
if not version.startswith(b"RFB 003."):
    sys.exit(f"the first frame is {version!r}, not an RFB version")
print("display-test: websockify on port 6080 answered", version.decode().strip())

own = socket.gethostbyname(socket.gethostname())
handshake(own, 6080)
try:
    socket.create_connection((own, 5900), timeout=5).close()
    sys.exit(f"the VNC port answers on {own}, not only on the loopback")
except ConnectionRefusedError:
    pass
socket.create_connection(("127.0.0.1", 5900), timeout=5).close()
print(f"display-test: VNC answers on 127.0.0.1:5900 and not on {own}:5900; websockify answers on {own}:6080")
PY
IN
echo "display-test: the display Feature on $base installed within what a build keeps and shows its screen over websockify"
