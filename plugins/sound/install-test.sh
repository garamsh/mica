#!/usr/bin/env bash
# install-test.sh runs the sound Feature's install.sh as a build runs it, against stand-ins of apt-get
# and WirePlumber. It checks what it installs, and that a base with another WirePlumber and a driver that
# is missing or does not run fail the install. Then it runs the two services it installed against
# stand-ins of the driver and the sound server's programs: each starts its driver on the port
# devcontainer-feature.json names, one sound server serves both, whose sockets are there once WirePlumber
# knows both devices, nothing is left once both ended, and a part of the server that ends takes the rest
# with it.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$work"' EXIT

check_feature
for tool in cp install flock sleep env touch wc; do ln -sf "$(command -v "$tool")" "$work/tools/$tool"; done
# shellcheck disable=SC2016 # the stand-in expands it when it runs
printf '#!/bin/sh\nprintf "wireplumber\\nCompiled with libwireplumber 0.4.1\\nLinked with libwireplumber ${WIREPLUMBER:-0.4.13}\\n"\n' >"$work/bin/wireplumber"
chmod +x "$work/bin/wireplumber"
own=$feature
cp -r "$own" "$work/sound"
feature=$work/sound
mkdir -p "$feature/bin"
printf '#!/bin/sh\nexit 2\n' >"$feature/bin/mica-device-driver"
chmod +x "$feature/bin/mica-device-driver"

p=$(run)
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends pipewire pipewire-alsa wireplumber dbus-x11' ] \
  || fail "apt-get was run as $(cat "$work/log.apt")"
diff -r --exclude mica-device-driver "$own/mica-sound" "$p/lib/mica-sound" || fail "the sound server's files were not installed"
must_fail "a base with WirePlumber 0.5" WIREPLUMBER=0.5.8
printf '#!/bin/sh\nexit 126\n' >"$feature/bin/mica-device-driver"
must_fail "a driver that does not run on the base"
rm "$feature/bin/mica-device-driver"
must_fail "a Feature without the driver"

# The stand-ins say how they were started, and stay.
stay() { printf '#!/bin/sh\necho "%s $*" >>"$SAID"\n%s\nexec sleep 60.25\n' "$(basename "$1")" "${2:-}" >"$1"; chmod +x "$1"; }
stay "$p/lib/mica-sound/mica-device-driver"
stay "$work/bin/wireplumber"
# shellcheck disable=SC2016 # the stand-in expands it when it runs
stay "$work/bin/pipewire" 'for s in native pipewire-0; do python3 -I -c "import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])" "$PIPEWIRE_RUNTIME_DIR/$s"; done'
printf '#!/bin/sh\ncat "%s/devices"\n' "$work" >"$work/bin/pw-metadata"
chmod +x "$work/bin/pw-metadata"
ln -s "$(command -v python3)" "$work/tools/python3"
sound=$(mktemp -d)
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$work" "$sound"' EXIT
: >"$work/said"
start() {
  env -i PATH="$work/bin:$work/tools" SAID="$work/said" MICA_SOUND_RUN="$sound" "$p/bin/$1" &
}
# said waits until the programs said the lines $1, in any order.
said() {
  for _ in $(seq 100); do
    [ "$(sort "$work/said")" != "$(sort <<<"$1")" ] || return 0
    sleep 0.1
  done
  fail "the services started $(sort "$work/said"), not $1"
}
# runs waits until as many of the stand-ins run as $1 says.
runs() {
  for _ in $(seq 100); do
    [ "$(pgrep -cxf 'sleep 60.25' -s 0 || true)" -ne "$1" ] || return 0
    sleep 0.1
  done
  fail "$(pgrep -cxf 'sleep 60.25' -s 0) of the services' programs run, not $1: $2"
}
server=$'pipewire -c '$p/lib/mica-sound/pipewire.conf$'\nwireplumber '
speaker='mica-device-driver speaker --port 1104'
microphone='mica-device-driver microphone --port 1105'

# knows has WirePlumber's stand-in know the devices $@.
knows() {
  local device
  for device; do echo "update: id:0 key:'default.audio.$device' value:'{\"name\":\"mica-$device\"}' type:'Spa:String:JSON'"; done >"$work/devices"
}

knows sink
start mica-sound-speaker
one=$!
said "$speaker"$'\n'"$server"
sleep 0.5
for socket in pipewire-0 native; do
  [ ! -e "$sound/$socket" ] || fail "programs find $socket before WirePlumber knows both devices"
done
knows sink source
for socket in pipewire-0 native; do
  for _ in $(seq 100); do [ ! -S "$sound/$socket" ] || break; sleep 0.1; done
  [ -S "$sound/$socket" ] || fail "programs do not find $socket"
done
start mica-sound-microphone
two=$!
said "$microphone"$'\n'"$speaker"$'\n'"$server"
kill "$one"
sleep 0.5
runs 3 "the microphone's driver and the sound server"
kill "$two"
runs 0 "no device is on"
sleep 0.5
said "$microphone"$'\n'"$speaker"$'\n'"$server"

# What a server left does not keep the next from its start.
rm -f "$sound/server.d"/*
mkdir -p "$sound/server.d/native/left"
: >"$work/said"
start mica-sound-speaker
one=$!
said "$speaker"$'\n'"$server"
runs 3 "the speaker's driver and the sound server"
kill "$(pgrep -xf 'sleep 60.25' -s 0 | grep -vx "$one" | head -n 1)"
runs 1 "a part of the sound server ended"
start mica-sound-microphone
said "$microphone"$'\n'"$speaker"$'\n'"$server"$'\n'"$server"

python3 -I - "$own" <<'PY'
import json, sys
for driver in json.load(open(sys.argv[1] + "/devcontainer-feature.json"))["customizations"]["mica"]["drivers"]:
    if not open(f"{sys.argv[1]}/services/{driver['service']}").read().endswith(f"{driver['kind'].split('/')[0]} --port {driver['port']}\n"):
        sys.exit(f"install-test: {driver['service']} does not serve {driver['kind']} on port {driver['port']}")
PY
echo "install-test: the sound Feature installed, refused another WirePlumber and a driver that is missing or does not run, and its sound server ran as long as one of its drivers did"
