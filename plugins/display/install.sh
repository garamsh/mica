#!/usr/bin/env bash
# Installs a virtual screen (Xvfb), a light window manager (Openbox), a VNC server (x11vnc) and
# websockify from the base's apt packages, the programs of services/ (the seven services and the
# wait two of them share) and the device driver make display-driver left in bin/ under the prefix, and the screen's settings in /etc/mica-display.conf, which the services read. A plugin layer keeps
# only /usr, /opt and /etc and a build refuses any other write (ADR 0122 item 5), so what the
# packages' scripts change elsewhere, such as under /var, is put back as it was.
set -euo pipefail

resolution=${RESOLUTION:-1280x800}
depth=${DEPTH:-24}
prefix=${PREFIX:-/usr/local}
# MICA_DISPLAY_ROOT, empty in a build, is where /etc and /var are; the tests set it.
root=${MICA_DISPLAY_ROOT:-}
conf=$root/etc/mica-display.conf

fail() { echo "display: $*" >&2; exit 1; }

[[ $resolution =~ ^[1-9][0-9]{2,4}x[1-9][0-9]{2,4}$ ]] || fail "the resolution $resolution is not <width>x<height>"
case $depth in 16 | 24) ;; *) fail "the depth $depth is not 16 or 24" ;; esac
command -v apt-get >/dev/null || fail "the base has no apt-get; the display plugin installs Debian or Ubuntu packages"

here=$(cd "$(dirname "$0")" && pwd)
driver=$here/bin/mica-device-driver
[ -f "$driver" ] || fail "$driver is not there; make display-driver builds it"
# With no arguments it says how it is called and exits with 2, which shows that it runs on this base.
rc=0
"$driver" 2>/dev/null || rc=$?
[ "$rc" -eq 2 ] || fail "$driver does not run on this base: exit status $rc"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Every entry outside /usr, /opt and /etc, the trees a build drops (ADR 0152 item 3) and this
# Feature's own directory: its path, a tab, and what a build compares of it.
outside() {
  local prune=() p
  for p in proc sys dev usr opt etc tmp run var/tmp var/run var/cache var/log var/lib/apt var/lib/dpkg \
    var/lib/rpm var/lib/dnf var/lib/yum lib/apk/db; do
    prune+=(-path "$root/$p" -o)
  done
  find "$root/" -xdev \( "${prune[@]}" -path "$here" \) -prune -o \
    -printf '%p\t%y %m %U %G %s %T@ %l\n' | LC_ALL=C sort
}
outside >"$work/before"
cut -f1 "$work/before" >"$work/before.paths"
tar -cpf "$work/before.tar" --format=posix --no-recursion --verbatim-files-from -P -T "$work/before.paths"

export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y --no-install-recommends xvfb openbox x11vnc websockify

outside >"$work/after"
cut -f1 "$work/after" >"$work/after.paths"
LC_ALL=C comm -13 "$work/before.paths" "$work/after.paths" | tac | while IFS= read -r path; do
  rm -rf -- "$path"
done
LC_ALL=C comm -23 "$work/before" "$work/after" | cut -f1 >"$work/changed"
if [ -s "$work/changed" ]; then
  tar -xpf "$work/before.tar" -P --no-recursion --verbatim-files-from -T "$work/changed"
fi

mkdir -p "$prefix/bin"
for program in "$driver" "$here"/services/mica-display-*; do
  install -m 0755 "$program" "$prefix/bin/"
done
mkdir -p "$(dirname "$conf")"
cat >"$conf" <<EOF
# The display plugin's settings, which its services read.
RESOLUTION=$resolution
DEPTH=$depth
EOF
echo "display: a ${resolution}x$depth screen on :1, VNC on 127.0.0.1:5900, websockify on port 6080"
