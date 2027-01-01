#!/usr/bin/env bash
# real-install-test.sh installs the Feature of each plugin that this script names (node, python,
# go, rust, docker, sound, elements, git-trailer and wayland) for real in a container of each base, debian:bookworm and ubuntu:24.04 by
# default or the images given as arguments, with the network, as root and with the modes that mica plugin
# build gives a Feature's files. For each it checks that the install wrote nothing outside /usr, /opt and /etc but the trees a
# build drops, compared as the build compares them (ADR 0152 item 3), so a build would not refuse
# it, and that what it installed runs, for a user other than root where a workspace's user runs it.
# The servers of sound, elements and wayland, which the Guest Agent starts as root, it starts as root too,
# twice, the second over what the first left, and checks that they run as their own users.
# IDS, a space-separated list, names fewer of them. It needs docker, the network and what make
# device-driver builds, so make test does not run it: make test-plugins does.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
command -v docker >/dev/null || { echo "real-install-test: docker is not installed" >&2; exit 1; }
[ $# -gt 0 ] || set -- debian:bookworm ubuntu:24.04

# Each Feature and what is run as the user nobody, with a home, once it is installed.
# shellcheck disable=SC2016 # each check is expanded in the container
declare -A checks=(
  [node]='node --version && npm --version && node -e "require(\"https\")"'
  [python]='python3 --version && python3 -c "import ssl, sqlite3, venv" && pip3 --version'
  [go]='cd "$(mktemp -d)" && printf "package main\nfunc main() { println(\"ok\") }\n" >m.go && go run m.go'
  [rust]='cd "$(mktemp -d)" && cargo new -q hello && cd hello && cargo run -q'
  [docker]='docker --version && docker compose version && dockerd --version && test -x /usr/local/bin/mica-docker && /usr/sbin/iptables --version | grep -q legacy'
  [sound]='export MICA_SOUND_RUN=$(mktemp -d) && export PIPEWIRE_RUNTIME_DIR=$MICA_SOUND_RUN && flock -s "$MICA_SOUND_RUN/drivers" timeout 20 bash -c "/usr/local/lib/mica-sound/server & until pw-metadata | grep default.audio.source.*mica-microphone; do sleep 0.1; done; pw-metadata | grep default.audio.sink.*mica-speaker"'
  [elements]='export MICA_ELEMENTS_RUN=$(mktemp -d) && flock -s "$MICA_ELEMENTS_RUN/driver" timeout 20 bash -c "/usr/local/lib/mica-elements/bus & until [ -S $MICA_ELEMENTS_RUN/bus ]; do sleep 0.1; done; dbus-send --bus=unix:path=$MICA_ELEMENTS_RUN/bus --print-reply --dest=org.a11y.atspi.Registry /org/a11y/atspi/accessible/root org.a11y.atspi.Accessible.GetChildren"'
  [wayland]='export MICA_WAYLAND_RUN=$(mktemp -d) MICA_WAYLAND_TMP=$(mktemp -d) && timeout 20 bash -c "/usr/local/lib/mica-wayland/screen & until SWAYSOCK=$MICA_WAYLAND_RUN/screen.d/control/sway swaymsg -t get_outputs | grep -q 1280; do sleep 0.1; done"'
  [git-trailer]='cd "$(mktemp -d)" && git init -q && git config user.name n && git config user.email n@example.test && echo a >a && git add a && COMMIT_TRAILERS="Acting-As: bot" git commit -q -m m && git log -1 --format=%B | grep -qx "Acting-As: bot"'
)

# What is run as root once the check above passed: a server started as root leaves root for another user,
# which one started by a user never does.
# shellcheck disable=SC2016 # each check is expanded in the container
declare -A root_checks=(
  [sound]='export MICA_SOUND_RUN=$(mktemp -d) && chmod 755 "$MICA_SOUND_RUN" && export PIPEWIRE_RUNTIME_DIR=$MICA_SOUND_RUN
exec 7>"$MICA_SOUND_RUN/drivers" && flock -s 7
for start in first second; do
  /usr/local/lib/mica-sound/server 7>&- & server=$!
  answers $server "pw-metadata | grep -q default.audio.sink.*mica-speaker"
  answers $server "pw-metadata | grep -q default.audio.source.*mica-microphone"
  runs_as pipewire 61100 && runs_as wireplumber 61100
  # It ends with whatever status the first of its parts did.
  end pipewire
  wait $server || true
done'
  [elements]='export MICA_ELEMENTS_RUN=$(mktemp -d) && chmod 755 "$MICA_ELEMENTS_RUN"
exec 7>"$MICA_ELEMENTS_RUN/driver" && flock -s 7
for start in first second; do
  /usr/local/lib/mica-elements/bus 7>&- & server=$!
  answers $server "dbus-send --bus=unix:path=$MICA_ELEMENTS_RUN/bus --print-reply --dest=org.a11y.atspi.Registry /org/a11y/atspi/accessible/root org.a11y.atspi.Accessible.GetChildren"
  runs_as dbus-daemon "$(id -u daemon)" && runs_as at-spi2-registr "$(id -u daemon)"
  end dbus-daemon && wait $server
done'
  # Another user reaches the screen, and the server of X it starts for the first program, and not what
  # controls it. Killed, it leaves what the second start has to go over.
  [wayland]='own=/run/mica-wayland/screen.d
for start in first second; do
  /usr/local/lib/mica-wayland/screen & server=$!
  answers $server "perl -MIO::Socket::UNIX -e \"IO::Socket::UNIX->new(q($own/wayland-1)) or die\""
  answers $server "perl -MIO::Socket::UNIX -e \"my \\\$x = IO::Socket::UNIX->new(q(/tmp/.X11-unix/X0)) or die; \\\$x->syswrite(pack q(CxS4x2), 0x6c, 11); \\\$x->sysread(my \\\$said, 1); exit(ord(\\\$said) != 1)\""
  runs_as sway 61101 && runs_as Xwayland 61101
  ! SWAYSOCK=$own/control/sway su -s /bin/bash nobody -c "swaymsg -t get_version" || fail "another user controls the screen"
  kill -9 $server
  wait $server || true
done'
)

for base in "$@"; do
  for id in ${IDS:-node python go rust docker sound elements git-trailer wayland}; do
    # The Feature's containerEnv, as the plugin's /etc/profile.d script exports it.
    env_sh=$(python3 -I -c 'import json, sys
for k, v in json.load(open(sys.argv[1])).get("containerEnv", {}).items():
    print(f"export {k}=\"{v}\"")' "$here/$id/devcontainer-feature.json")
    docker run --rm -i -v "$here/$id:/feature:ro" -e "CHECK=${checks[$id]}" -e "ROOT_CHECK=${root_checks[$id]:-}" \
      -e "ID=$id" -e "ENV_SH=$env_sh" "$base" bash -s <<'IN'
set -euo pipefail
fail() { echo "real-install-test: $ID: $*" >&2; exit 1; }
entries() {
  find / -xdev \( -path /proc -o -path /sys -o -path /dev -o -path /feature -o -path /usr -o -path /opt \
    -o -path /etc -o -path /tmp -o -path /run -o -path /var/tmp -o -path /var/run -o -path /var/cache \
    -o -path /var/log -o -path /var/lib/apt -o -path /var/lib/dpkg \) -prune -o \
    \( -type d -printf '%p d %m %u %g\n' \) -o -printf '%p %y %m %u %g %s %T@ %l\n' | LC_ALL=C sort
}

entries >/tmp/before
# A build sends the files without their modes, and only root may run the programs among them.
cp -R --no-preserve=mode /feature /tmp/feature && chmod -R u+x /tmp/feature
(cd /tmp/feature && ./install.sh) >/tmp/install.log 2>&1 || { tail -30 /tmp/install.log; fail "install.sh failed"; }
entries >/tmp/after
diff /tmp/before /tmp/after || fail "the install wrote outside /usr, /opt and /etc and the trees a build drops"
printf '%s\n' "$ENV_SH" >/tmp/env.sh
mkdir -p /home/user && chown nobody /home/user
su -s /bin/bash nobody -c ". /tmp/env.sh; export HOME=/home/user USER=nobody; $CHECK" >/tmp/check.log 2>&1 \
  || { cat /tmp/check.log; fail "what it installed does not run for a user"; }
if [ -n "$ROOT_CHECK" ]; then
  # The processes named $1, as the kernel names them.
  named() { local p; for p in /proc/[0-9]*; do [ "$(cat "$p/comm" 2>/dev/null)" != "$1" ] || echo "${p#/proc/}"; done; }
  runs_as() { [ "$(stat -c %u "/proc/$(named "$1")")" = "$2" ] || fail "$1 does not run as the user $2"; }
  end() { kill "$(named "$1")"; }
  # Waits until the command $2 succeeds for the user nobody, while the server $1 runs.
  answers() {
    until su -s /bin/bash nobody -c "$2" >/dev/null 2>&1; do
      kill -0 "$1" || fail "the server ended before it answered"
      sleep 0.1
    done
  }
  export -f named runs_as end answers fail
  # What the check above left runs on, holding its driver's lock: all of it is the user's.
  for p in /proc/[0-9]*; do [ "$(stat -c %u "$p" 2>/dev/null)" != "$(id -u nobody)" ] || kill -9 "${p#/proc/}" 2>/dev/null || true; done
  timeout 60 bash -euo pipefail -c "$ROOT_CHECK" >/tmp/root.log 2>&1 \
    || { cat /tmp/root.log; fail "what it installed does not start as root, or not a second time"; }
fi
echo "real-install-test: $ID: $(tail -n 1 /tmp/install.log)"
IN
  done
  echo "real-install-test: on $base, every Feature installed within what a build keeps and runs for a user"
done
