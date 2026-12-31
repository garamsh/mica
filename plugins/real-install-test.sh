#!/usr/bin/env bash
# real-install-test.sh installs each default plugin's Feature that this script names (node, python,
# go, rust, docker, sound, elements and git-trailer) for real in a container of each base, debian:bookworm and ubuntu:24.04 by
# default or the images given as arguments, with the network, as root as mica plugin build runs
# it. For each it checks that the install wrote nothing outside /usr, /opt and /etc but the trees a
# build drops, compared as the build compares them (ADR 0152 item 3), so a build would not refuse
# it, and that what it installed runs, for a user other than root where a workspace's user runs it.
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
  [git-trailer]='cd "$(mktemp -d)" && git init -q && git config user.name n && git config user.email n@example.test && echo a >a && git add a && COMMIT_TRAILERS="Acting-As: bot" git commit -q -m m && git log -1 --format=%B | grep -qx "Acting-As: bot"'
)

for base in "$@"; do
  for id in ${IDS:-node python go rust docker sound elements git-trailer}; do
    # The Feature's containerEnv, as the plugin's /etc/profile.d script exports it.
    env_sh=$(python3 -I -c 'import json, sys
for k, v in json.load(open(sys.argv[1])).get("containerEnv", {}).items():
    print(f"export {k}=\"{v}\"")' "$here/$id/devcontainer-feature.json")
    docker run --rm -i -v "$here/$id:/feature:ro" -e "CHECK=${checks[$id]}" -e "ID=$id" -e "ENV_SH=$env_sh" "$base" bash -s <<'IN'
set -euo pipefail
fail() { echo "real-install-test: $ID: $*" >&2; exit 1; }
entries() {
  find / -xdev \( -path /proc -o -path /sys -o -path /dev -o -path /feature -o -path /usr -o -path /opt \
    -o -path /etc -o -path /tmp -o -path /run -o -path /var/tmp -o -path /var/run -o -path /var/cache \
    -o -path /var/log -o -path /var/lib/apt -o -path /var/lib/dpkg \) -prune -o \
    \( -type d -printf '%p d %m %u %g\n' \) -o -printf '%p %y %m %u %g %s %T@ %l\n' | LC_ALL=C sort
}

entries >/tmp/before
(cd /feature && ./install.sh) >/tmp/install.log 2>&1 || { tail -30 /tmp/install.log; fail "install.sh failed"; }
entries >/tmp/after
diff /tmp/before /tmp/after || fail "the install wrote outside /usr, /opt and /etc and the trees a build drops"
printf '%s\n' "$ENV_SH" >/tmp/env.sh
mkdir -p /home/user && chown nobody /home/user
su -s /bin/bash nobody -c ". /tmp/env.sh; export HOME=/home/user USER=nobody; $CHECK" >/tmp/check.log 2>&1 \
  || { cat /tmp/check.log; fail "what it installed does not run for a user"; }
echo "real-install-test: $ID: $(tail -n 1 /tmp/install.log)"
IN
  done
  echo "real-install-test: on $base, every Feature installed within what a build keeps and runs for a user"
done
