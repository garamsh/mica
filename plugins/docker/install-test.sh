#!/usr/bin/env bash
# install-test.sh runs the docker Feature's install.sh as a build runs it, against stand-ins of
# apt-get, curl, gpg, dpkg and update-alternatives, with /etc, /var, os-release and the prefix in a
# temporary directory (MICA_PLUGIN_ROOT). It checks the packages asked for, that Docker's source is named to apt with
# the key fetched for the base's ID and with the base's own sources beside it while /etc/apt is
# left as it was, that a write the packages' scripts make under /var outside the trees a build
# drops is put back while one inside them is left, and that a key of another fingerprint, a base
# that is neither Debian nor Ubuntu and a base without apt-get fail the install, that iptables and
# ip6tables are set to the legacy ones, and that the service program mica-docker is installed. It
# checks that devcontainer-feature.json names its directory as its id and none of the members a plugin layer
# cannot carry (ADR 0152 item 3).
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "install-test: $*" >&2; exit 1; }

# tools holds only the commands install.sh runs, so a host's own apt-get, curl and gpg are not
# found; bin adds the stand-ins.
mkdir -p "$work/tools" "$work/bin"
for tool in bash sh env find sort tar comm cut tac rm mkdir mktemp dirname cat ln ls chmod awk install python3; do
  ln -s "$(command -v "$tool")" "$work/tools/$tool"
done
# apt-get logs its arguments and, at the last install, the sources it was given, and writes under
# /var as packages' scripts do.
cat >"$work/bin/apt-get" <<'STUB'
#!/bin/sh
set -eu
echo "$*" >>"$LOG"
case " $* " in
  *" install "*docker-ce*)
    for arg in "$@"; do
      case $arg in Dir::Etc::sourceparts=*) ls "${arg#*=}" >"$LOG.sources"; cat "${arg#*=}/docker.list" >"$LOG.list" ;; esac
    done
    mkdir -p "$MICA_PLUGIN_ROOT/var/lib/docker" "$MICA_PLUGIN_ROOT/var/lib/apt/lists"
    echo state >"$MICA_PLUGIN_ROOT/var/lib/docker/engine-id"
    echo changed >"$MICA_PLUGIN_ROOT/var/lib/pam/seen"
    echo list >"$MICA_PLUGIN_ROOT/var/lib/apt/lists/docker"
    ;;
esac
STUB
# curl logs the URL it fetches and writes a stand-in key.
cat >"$work/bin/curl" <<'STUB'
#!/bin/sh
out=; url=
while [ $# -gt 0 ]; do
  case $1 in -o) out=$2; shift 2 ;; -*) shift ;; *) url=$1; shift ;; esac
done
echo "$url" >>"$LOG.curl"
echo key >"$out"
STUB
# gpg shows the key as Docker's unless FINGERPRINT says otherwise, and dearmors to a stand-in.
cat >"$work/bin/gpg" <<'STUB'
#!/bin/sh
case $1 in
  --show-keys) printf 'pub:-:4096:1:8D81803C0EBFCD88:::::::scESA:\nfpr:::::::::%s:\nsub:-:4096:1:7EA0A9C3F273FCD8\nfpr:::::::::D3306A018370199E527AE7997EA0A9C3F273FCD8:\n' "${FINGERPRINT:-9DC858229FC7DD38854AE2D88D81803C0EBFCD88}" ;;
  --dearmor) cat >/dev/null; echo keyring ;;
esac
STUB
printf '#!/bin/sh\necho amd64\n' >"$work/bin/dpkg"
# shellcheck disable=SC2016 # the stand-in expands them when it runs
printf '#!/bin/sh\necho "$*" >>"$LOG.alternatives"\n' >"$work/bin/update-alternatives"
printf '#!/bin/sh\necho "Docker version 29.0.0, build stand-in"\n' >"$work/bin/dockerd"
chmod +x "$work/bin/"*

# run installs into a new root of the base $1 (an os-release ID) with the extra variables given and
# PATH $path (the stand-ins by default); it prints the root.
run() {
  local id=$1; shift
  local root path=${path:-$work/bin:$work/tools}
  root=$(mktemp -d "$work/root.XXXX")
  mkdir -p "$root/var/lib/pam" "$root/etc/apt/sources.list.d"
  printf 'ID=%s\nVERSION_CODENAME=bookworm\n' "$id" >"$root/etc/os-release"
  echo "Types: deb" >"$root/etc/apt/sources.list.d/base.sources"
  echo seen >"$root/var/lib/pam/seen"
  touch -d '2020-01-01 00:00:00' "$root/var/lib/pam/seen"
  : >"$work/log"; : >"$work/log.curl"; : >"$work/log.alternatives"
  (
    cd "$here"
    env -i PATH="$path" LOG="$work/log" TMPDIR="$work" MICA_PLUGIN_ROOT="$root" PREFIX="$root/usr/local" "$@" bash ./install.sh >"$work/out" 2>&1
  ) || { cat "$work/out" >&2; return 1; }
  echo "$root"
}

must_fail() {
  local what=$1; shift
  if run "$@" >/dev/null 2>&1; then fail "$what was installed"; fi
}

r=$(run debian)
grep -q '^update$' "$work/log" || fail "apt-get update of the base's sources did not run: $(cat "$work/log")"
grep -q '^install -y --no-install-recommends ca-certificates curl gpg$' "$work/log" || fail "the key's tools were installed as $(cat "$work/log")"
grep -q 'install -y --no-install-recommends docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin$' "$work/log" \
  || fail "Docker's packages were installed as $(cat "$work/log")"
[ "$(cat "$work/log.curl")" = https://download.docker.com/linux/debian/gpg ] || fail "the key was fetched from $(cat "$work/log.curl")"
grep -Eq '^deb \[arch=amd64 signed-by=[^]]*/docker.gpg\] https://download.docker.com/linux/debian bookworm stable$' "$work/log.list" \
  || fail "Docker's source was $(cat "$work/log.list")"
[ "$(cat "$work/log.sources")" = $'base.sources\ndocker.list' ] || fail "apt was given the sources $(cat "$work/log.sources")"
[ "$(ls "$r/etc/apt/sources.list.d")" = base.sources ] || fail "/etc/apt/sources.list.d was left holding $(ls "$r/etc/apt/sources.list.d")"
[ ! -e "$r/var/lib/docker" ] || fail "the new /var/lib/docker was left"
[ "$(cat "$work/log.alternatives")" = $'--set iptables /usr/sbin/iptables-legacy\n--set ip6tables /usr/sbin/ip6tables-legacy' ] \
  || fail "iptables was set as $(cat "$work/log.alternatives")"
cmp -s "$r/usr/local/bin/mica-docker" "$here/mica-docker" && [ -x "$r/usr/local/bin/mica-docker" ] || fail "mica-docker was not installed"
[ "$(cat "$r/var/lib/pam/seen")" = seen ] || fail "the changed /var/lib/pam/seen was not put back"
[ "$(date -r "$r/var/lib/pam/seen" +%Y)" = 2020 ] || fail "/var/lib/pam/seen was put back with another time"
[ "$(cat "$r/var/lib/apt/lists/docker")" = list ] || fail "a write under /var/lib/apt, which a build drops, was undone"

run ubuntu >/dev/null
[ "$(cat "$work/log.curl")" = https://download.docker.com/linux/ubuntu/gpg ] || fail "the key of an Ubuntu base was fetched from $(cat "$work/log.curl")"

must_fail "Docker's packages under a key of another fingerprint" debian FINGERPRINT=0000000000000000000000000000000000000000
must_fail "a base that is neither Debian nor Ubuntu" fedora
path=$work/tools must_fail "a base without apt-get" debian

python3 -I - "$here/devcontainer-feature.json" <<'PY' || fail "devcontainer-feature.json is not a Feature a plugin can be built from"
import json, os, sys
path = sys.argv[1]
m = json.load(open(path))
problems = []
if m.get("id") != os.path.basename(os.path.dirname(path)):
    problems.append("its id is not its directory's name")
if not m.get("version"):
    problems.append("it has no version")
refused = ["entrypoint", "mounts", "privileged", "capAdd", "securityOpt", "init", "onCreateCommand",
           "updateContentCommand", "postCreateCommand", "postStartCommand", "postAttachCommand"]
problems += ["it sets " + k for k in refused if m.get(k) not in (None, False)]
if problems:
    sys.exit(path + ": " + "; ".join(problems))
PY

echo "install-test: the docker Feature installed Docker's packages under Docker's key for Debian and Ubuntu, left /etc/apt as it was, put /var back, and refused another key, another base and a base without apt-get"
