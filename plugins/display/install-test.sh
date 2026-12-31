#!/usr/bin/env bash
# install-test.sh runs the display Feature's install.sh as a build runs it, its options as
# variables, against a stand-in apt-get and with /etc, /var and the prefix in a temporary directory
# (MICA_DISPLAY_ROOT). It checks the settings file, the service programs installed, the packages
# asked for, that a write the packages' scripts make under /var outside the trees a build drops is
# put back as it was while one inside them is left, and that a resolution or a depth the Feature
# does not take and a base without apt-get fail the install. It runs each service program against
# stand-ins of the programs they start and checks their arguments, and that the window manager and
# the VNC server start only once the screen's socket is there. It checks that
# devcontainer-feature.json names its directory as its id, the options install.sh reads, DISPLAY,
# and none of the members a plugin layer cannot carry (ADR 0152 item 3).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
# A service still running after a failure is stopped; with none, kill fails, which errexit must not
# turn into the script's exit status.
trap 'kill $(jobs -p) 2>/dev/null || true; rm -rf "$work"' EXIT

fail() { echo "install-test: $*" >&2; exit 1; }

# tools holds only the commands install.sh and the stand-ins run, so a host's own apt-get is not
# found; bin adds the stand-in apt-get.
mkdir -p "$work/tools" "$work/bin"
for tool in bash sh env find sort tar comm cut tac rm mkdir install mktemp dirname cat sed touch sleep python3; do
  ln -s "$(command -v "$tool")" "$work/tools/$tool"
done
# The stand-in apt-get logs its arguments and, at install, writes under /var as packages' scripts
# do: a new file and a changed one outside the trees a build drops, and a file inside one.
cat >"$work/bin/apt-get" <<'STUB'
#!/bin/sh
set -eu
echo "$*" >>"$LOG"
[ "$1" = install ] || exit 0
mkdir -p "$MICA_DISPLAY_ROOT/var/lib/systemd/new" "$MICA_DISPLAY_ROOT/var/lib/apt/lists"
echo enabled >"$MICA_DISPLAY_ROOT/var/lib/systemd/new/unit"
echo changed >"$MICA_DISPLAY_ROOT/var/lib/pam/seen"
echo list >"$MICA_DISPLAY_ROOT/var/lib/apt/lists/repo"
STUB
chmod +x "$work/bin/apt-get"

# The Feature with a stand-in of the driver, which make device-driver builds.
cp -r "$here" "$work/feature"
mkdir -p "$work/feature/bin"
printf '#!/bin/sh\nexit 2\n' >"$work/feature/bin/mica-device-driver"
chmod +x "$work/feature/bin/mica-device-driver"

# run installs into a new root with the extra variables given and PATH $path (the stand-in apt-get
# by default); it prints the root.
run() {
  local root path=${path:-$work/bin:$work/tools}
  root=$(mktemp -d "$work/root.XXXX")
  mkdir -p "$root/var/lib/pam" "$root/etc" "$root/tmp"
  echo seen >"$root/var/lib/pam/seen"
  touch -d '2020-01-01 00:00:00' "$root/var/lib/pam/seen"
  : >"$work/log"
  (
    cd "$work/feature"
    env -i PATH="$path" LOG="$work/log" TMPDIR="$work" MICA_DISPLAY_ROOT="$root" PREFIX="$root/usr/local" \
      "$@" bash ./install.sh >"$work/out" 2>&1
  ) || { cat "$work/out" >&2; return 1; }
  echo "$root"
}

must_fail() {
  local what=$1; shift
  if run "$@" >/dev/null 2>&1; then fail "$what was installed"; fi
}

r=$(run)
[ "$(grep -v '^#' "$r/etc/mica-display.conf")" = $'RESOLUTION=1280x800\nDEPTH=24' ] || fail "the default settings are $(cat "$r/etc/mica-display.conf")"
[ "$(cat "$work/log")" = $'update\ninstall -y --no-install-recommends xvfb openbox x11vnc websockify' ] || fail "apt-get was run as $(cat "$work/log")"
for program in screen wm vnc web wait monitor pointer keyboard; do
  [ -x "$r/usr/local/bin/mica-display-$program" ] || fail "no $r/usr/local/bin/mica-display-$program"
done
[ -x "$r/usr/local/bin/mica-device-driver" ] || fail "no $r/usr/local/bin/mica-device-driver"
[ ! -e "$r/var/lib/systemd" ] || fail "the new /var/lib/systemd was left: $(find "$r/var/lib/systemd")"
[ "$(cat "$r/var/lib/pam/seen")" = seen ] || fail "the changed /var/lib/pam/seen was not put back"
[ "$(date -r "$r/var/lib/pam/seen" +%Y)" = 2020 ] || fail "/var/lib/pam/seen was put back with another time"
[ "$(cat "$r/var/lib/apt/lists/repo")" = list ] || fail "a write under /var/lib/apt, which a build drops, was undone"

r=$(run RESOLUTION=1920x1080 DEPTH=16)
[ "$(grep -v '^#' "$r/etc/mica-display.conf")" = $'RESOLUTION=1920x1080\nDEPTH=16' ] || fail "the pinned settings are $(cat "$r/etc/mica-display.conf")"

must_fail "a resolution that is not <width>x<height>" RESOLUTION='1280x800;rm'
must_fail "a resolution of no height" RESOLUTION=1280x
must_fail "a depth of 32" DEPTH=32
path=$work/tools must_fail "a base without apt-get"
printf '#!/bin/sh\nexit 126\n' >"$work/feature/bin/mica-device-driver"
must_fail "a driver that does not run on the base"
rm "$work/feature/bin/mica-device-driver"
must_fail "a Feature without the driver"

# The service programs, against stand-ins that print how they were started. They are started by their
# paths and with a PATH that lacks their directory, as a container's own PATH can.
mkdir -p "$work/svc"
rm "$r/usr/local/bin/mica-device-driver"
for program in "$work/svc/"{Xvfb,openbox,x11vnc,websockify} "$r/usr/local/bin/mica-device-driver"; do
  # shellcheck disable=SC2016 # the stand-in expands them when it runs
  printf '#!/bin/sh\necho "%s DISPLAY=${DISPLAY:-} $*" >>"$SVCLOG"\n' "$(basename "$program")" >"$program"
  chmod +x "$program"
done
service() {
  env -i PATH="$work/svc:$work/tools" SVCLOG="$work/svclog" MICA_DISPLAY_ROOT="$r" "$r/usr/local/bin/$1"
}
: >"$work/svclog"
service mica-display-screen
service mica-display-web
[ "$(cat "$work/svclog")" = $'Xvfb DISPLAY= :1 -screen 0 1920x1080x16 -nolisten tcp -noreset -nolock\nwebsockify DISPLAY= 6080 127.0.0.1:5900' ] \
  || fail "the screen and websockify were started as $(cat "$work/svclog")"

: >"$work/svclog"
for device in monitor pointer keyboard; do service "mica-display-$device"; done
[ "$(cat "$work/svclog")" = $'mica-device-driver DISPLAY=:1 monitor --port 1101\nmica-device-driver DISPLAY=:1 pointer --port 1102\nmica-device-driver DISPLAY=:1 keyboard --port 1103' ] \
  || fail "the drivers were started as $(cat "$work/svclog")"

: >"$work/svclog"
service mica-display-wm &
wm=$!
service mica-display-vnc &
vnc=$!
sleep 0.5
[ ! -s "$work/svclog" ] || fail "a service started before the screen's socket was there: $(cat "$work/svclog")"
mkdir -p "$r/tmp/.X11-unix"
python3 -I -c 'import socket, sys; socket.socket(socket.AF_UNIX).bind(sys.argv[1])' "$r/tmp/.X11-unix/X1"
wait "$wm" "$vnc"
[ "$(sort "$work/svclog")" = $'openbox DISPLAY=:1 \nx11vnc DISPLAY= -display :1 -localhost -noipv6 -rfbport 5900 -forever -shared -nopw -quiet' ] \
  || fail "the window manager and the VNC server were started as $(cat "$work/svclog")"

python3 -I - "$here/devcontainer-feature.json" <<'PY' || fail "devcontainer-feature.json is not a Feature a plugin can be built from"
import json, os, sys
path = sys.argv[1]
m = json.load(open(path))
problems = []
if m.get("id") != os.path.basename(os.path.dirname(path)):
    problems.append("its id is not its directory's name")
if not m.get("version"):
    problems.append("it has no version")
if set(m.get("options", {})) != {"resolution", "depth"}:
    problems.append("its options are not resolution and depth, which install.sh reads")
if m.get("containerEnv") != {"DISPLAY": ":1"}:
    problems.append("its containerEnv is not DISPLAY=:1, the screen the services start")
for d in m["customizations"]["mica"]["drivers"]:
    program = os.path.join(os.path.dirname(path), "services", d["service"])
    if f"{d['kind'].split('/')[0]} --port {d['port']}\n" not in open(program).read():
        problems.append(f"{d['service']} does not serve {d['kind']} on port {d['port']}")
refused = ["entrypoint", "mounts", "privileged", "capAdd", "securityOpt", "init", "onCreateCommand",
           "updateContentCommand", "postCreateCommand", "postStartCommand", "postAttachCommand"]
problems += ["it sets " + k for k in refused if m.get(k) not in (None, False)]
if problems:
    sys.exit(path + ": " + "; ".join(problems))
PY

echo "install-test: the display Feature installed with its default and pinned settings, put /var back, refused a bad resolution, a bad depth, a base without apt-get and a driver that is missing or does not run, and its services started as the screen needs"
