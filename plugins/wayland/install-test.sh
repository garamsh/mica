#!/usr/bin/env bash
# install-test.sh runs the wayland Feature's install.sh as a build runs it, against stand-ins of apt-get
# and sway. It checks what it installs with the default and another resolution, and that a resolution that
# is none and a driver that is missing or does not run fail the install. Then it runs the services it
# installed against stand-ins of the driver, of sway and of what makes another user of root: each driver
# is started on the port devcontainer-feature.json names and on the socket its containerEnv names, all of
# them as one user that is not root, and a screen before this one leaves nothing in its way.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

check_feature resolution
for tool in install; do ln -s "$(command -v "$tool")" "$work/tools/$tool"; done
own=$feature
cp -r "$own" "$work/wayland"
feature=$work/wayland
mkdir -p "$feature/bin"
printf '#!/bin/sh\nexit 2\n' >"$feature/bin/mica-device-driver"
# With the modes that a build gives them, which let root alone run a program.
find "$feature" -type f -exec chmod 0644 {} + && chmod -R u+x "$feature"
script "$work/bin/sway" "sway version 1.9"

p=$(run)
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends sway xwayland' ] || fail "apt-get was run as $(cat "$work/log.apt")"
grep -qx 'output HEADLESS-1 mode --custom 1280x800@[0-9]*Hz' "$p/lib/mica-wayland/sway.conf" || fail "the default screen is $(cat "$p/lib/mica-wayland/sway.conf")"
diff -r --exclude mica-device-driver --exclude sway.conf "$own/mica-wayland" "$p/lib/mica-wayland" || fail "the screen's programs were not installed"
for program in as-user driver mica-device-driver screen xwayland; do
  [ "$(stat -c %a "$p/lib/mica-wayland/$program")" = 755 ] || fail "$program does not run for the screen's user"
done
other=$(run RESOLUTION=1920x1080)
grep -q 'custom 1920x1080@' "$other/lib/mica-wayland/sway.conf" || fail "the screen of 1920x1080 is $(cat "$other/lib/mica-wayland/sway.conf")"
must_fail "a resolution that is not <width>x<height>" RESOLUTION='1280x800;rm'
must_fail "a resolution of no height" RESOLUTION=1280x
printf '#!/bin/sh\nexit 126\n' >"$feature/bin/mica-device-driver"
must_fail "a driver that does not run on the base"
rm "$feature/bin/mica-device-driver"
must_fail "a Feature without the driver"

# The stand-ins say how they were started.
says() {
  # shellcheck disable=SC2016 # the stand-in expands them when it runs
  printf '#!/bin/sh\necho "%s $* on ${WAYLAND_DISPLAY:-none} in $XDG_RUNTIME_DIR, umask $(umask)" >>"$SAID"\n' "$(basename "$1")" >"$1"
  chmod +x "$1"
}
says "$p/lib/mica-wayland/mica-device-driver"
says "$work/bin/sway"
script "$work/bin/id" 0
# shellcheck disable=SC2016 # the stand-ins expand them when they run
{
  printf '#!/bin/sh\necho "$1" >>"$SAID"\n' >"$work/bin/chown"
  printf '#!/bin/sh\necho "setpriv $1 $2 $3 $4" >>"$SAID"\nwhile [ "$1" != -- ]; do shift; done\nshift\nexec "$@"\n' >"$work/bin/setpriv"
}
chmod +x "$work/bin/"*
screen=$work/run/screen.d
mkdir "$work/tmp"
# start runs a service to its end with what the test's host has as its DISPLAY and its WAYLAND_DISPLAY.
start() {
  : >"$work/said"
  (umask 022; env -i PATH="$work/bin:$work/tools" SAID="$work/said" DISPLAY=:7 WAYLAND_DISPLAY=wayland-7 \
    MICA_WAYLAND_RUN="$work/run" MICA_WAYLAND_TMP="$work/tmp" "$p/bin/$1")
}
user='setpriv --reuid 61101 --regid 61101'

started=$'61101:61101\n'"$user"$'\n'"sway --config $p/lib/mica-wayland/sway.conf on none in $screen, umask 0000"
start mica-wayland-screen
[ "$(cat "$work/said")" = "$started" ] || fail "the screen was started as $(cat "$work/said")"
modes() { stat -c %a "$screen" "$screen/control" "$work/tmp/.X11-unix" | tr '\n' ' '; }
[ "$(modes)" = "755 700 1777 " ] || fail "the directories have the modes $(modes)"

# What a screen before left, and what a program put in the way of the sockets of X.
touch "$screen/mica-pointer-wayland-1" "$screen/control/sway" "$work/tmp/.X0-lock"
mkdir "$work/elsewhere"
rm -r "$work/tmp/.X11-unix"
ln -s "$work/elsewhere" "$work/tmp/.X11-unix"
start mica-wayland-screen
[ "$(cat "$work/said")" = "$started" ] || fail "the screen was started again as $(cat "$work/said")"
[ "$(ls -A "$screen" "$screen/control" "$work/tmp" | tr '\n' ' ')" = "$screen: control  $screen/control:  $work/tmp: .X11-unix " ] \
  || fail "a screen before this one left $(ls -AR "$screen" "$work/tmp")"
[ "$(modes)" = "755 700 1777 " ] || fail "the directories have the modes $(modes) the second time"
[ "$(stat -c %a "$work/elsewhere")" != 1777 ] || fail "a link in place of the directory of the sockets of X was followed"

python3 -I - "$own/devcontainer-feature.json" >"$work/declared" <<'PY'
import json, sys
m = json.load(open(sys.argv[1]))
for driver in m["customizations"]["mica"]["drivers"]:
    print(driver["service"], driver["kind"].split("/")[0], driver["port"], m["containerEnv"]["WAYLAND_DISPLAY"].removeprefix("/run/mica-wayland/"))
PY
[ "$(wc -l <"$work/declared")" -eq 3 ] || fail "the Feature declares $(cat "$work/declared")"
while read -r service device port socket; do
  start "$service"
  [ "$(cat "$work/said")" = "$user"$'\n'"mica-device-driver wayland $device --port $port on $work/run/$socket in $screen, umask 0022" ] \
    || fail "$service was started as $(cat "$work/said")"
done <"$work/declared"

echo "install-test: the wayland Feature installed with its default and another resolution, refused a bad resolution and a driver that is missing or does not run, and its screen and drivers started as one user that is not root"
