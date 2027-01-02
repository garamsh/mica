#!/usr/bin/env bash
# install-test.sh runs the elements Feature's install.sh as a build runs it, against a stand-in of apt-get.
# It checks what it installs, and that a driver that is missing or does not run fails the install. Then it
# runs the service it installed against stand-ins of the driver and the bus's programs: the driver is started
# on the port devcontainer-feature.json names, programs find the bus once its registry answers, a driver that
# is started again soon has the same bus, nothing is left some seconds after the last one ended, and a part
# of the bus that ends takes the other with it.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"
run=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$work" "$run"' EXIT

check_feature
for tool in cp install flock sleep wc python3; do ln -sf "$(command -v "$tool")" "$work/tools/$tool"; done
own=$feature
cp -r "$own" "$work/elements"
feature=$work/elements
mkdir -p "$feature/bin"
printf '#!/bin/sh\nexit 2\n' >"$feature/bin/mica-device-driver"
chmod +x "$feature/bin/mica-device-driver"

p=$(run)
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends dbus-daemon dbus-bin at-spi2-core' ] \
  || fail "apt-get was run as $(cat "$work/log.apt")"
diff -r --exclude mica-device-driver "$own/mica-elements" "$p/lib/mica-elements" || fail "the bus's files were not installed"
printf '#!/bin/sh\nexit 126\n' >"$feature/bin/mica-device-driver"
must_fail "a driver that does not run on the base"
rm "$feature/bin/mica-device-driver"
must_fail "a Feature without the driver"

# The stand-ins say how they were started, and stay.
stay() { printf '#!/bin/sh\necho "%s $*" >>"$SAID"\n%s\nexec sleep 60.5\n' "$(basename "$1")" "${2:-}" >"$1"; chmod +x "$1"; }
stay "$p/lib/mica-elements/mica-device-driver"
stay "$work/bin/at-spi2-registryd"
# shellcheck disable=SC2016 # the stand-in expands it when it runs
stay "$work/bin/dbus-daemon" 'python3 -I -c "import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])" "$HOME/bus"'
printf '#!/bin/sh\n[ -e "%s/answers" ]\n' "$work" >"$work/bin/dbus-send"
chmod +x "$work/bin/dbus-send"
: >"$work/said"
start() {
  env -i PATH="$work/bin:$work/tools" SAID="$work/said" MICA_ELEMENTS_RUN="$run" "$p/bin/mica-elements" &
}
# said waits until the programs said the lines $1, in any order.
said() {
  for _ in $(seq 100); do
    [ "$(sort "$work/said")" != "$(sort <<<"$1")" ] || return 0
    sleep 0.1
  done
  fail "the service started $(sort "$work/said"), not $1"
}
# runs waits until as many of the stand-ins run as $1 says.
runs() {
  for _ in $(seq 100); do
    [ "$(pgrep -cxf 'sleep 60.5' -s 0 || true)" -ne "$1" ] || return 0
    sleep 0.1
  done
  fail "$(pgrep -cxf 'sleep 60.5' -s 0) of the service's programs run, not $1: $2"
}
bus="dbus-daemon --config-file=$p/lib/mica-elements/bus.conf --address=unix:path=$run/bus.d/bus --nofork --nopidfile"$'\nat-spi2-registryd '
driver='mica-device-driver elements --port 1106'

start
one=$!
said "$driver"$'\n'"$bus"
sleep 0.5
[ ! -e "$run/bus" ] || fail "programs find the bus before its registry answers"
touch "$work/answers"
for _ in $(seq 100); do [ ! -S "$run/bus" ] || break; sleep 0.1; done
[ -S "$run/bus" ] || fail "programs do not find the bus"

kill "$one"
runs 2 "the driver ended and the bus waits for the next"
start
one=$!
said "$driver"$'\n'"$driver"$'\n'"$bus"
sleep 7
runs 3 "a driver that was started again has the bus of the one before"
kill "$one"
runs 0 "no driver runs"
# The service removes the link once its programs ended.
for _ in $(seq 100); do [ -e "$run/bus" ] || break; sleep 0.1; done
[ ! -e "$run/bus" ] || fail "programs find a bus that is gone"

# What a bus left does not keep the next from its start.
rm -f "$run/bus.d"/*
mkdir -p "$run/bus.d/bus/left"
: >"$work/said"
start
one=$!
said "$driver"$'\n'"$bus"
runs 3 "the driver and the bus"
kill "$(pgrep -xf 'sleep 60.5' -s 0 | grep -vx "$one" | head -n 1)"
runs 1 "a part of the bus ended"

python3 -I - "$own" <<'PY'
import json, sys
for driver in json.load(open(sys.argv[1] + "/devcontainer-feature.json"))["customizations"]["mica"]["drivers"]:
    if not open(f"{sys.argv[1]}/services/{driver['service']}").read().endswith(f"{driver['kind'].split('/')[0]} --port {driver['port']}\n"):
        sys.exit(f"install-test: {driver['service']} does not serve {driver['kind']} on port {driver['port']}")
PY
echo "install-test: the elements Feature installed, refused a driver that is missing or does not run, and its bus ran as long as a driver did and some seconds longer"
