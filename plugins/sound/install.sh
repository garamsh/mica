#!/usr/bin/env bash
# Installs a sound server without hardware, PipeWire with WirePlumber, from the base's apt packages, and
# under <prefix>/lib/mica-sound its configuration, the programs that start it and the device driver make
# device-driver left in bin/. The plugin's services are the drivers <prefix>/bin/mica-sound-speaker and
# mica-sound-microphone: the sound server runs only while one of them does.
set -euo pipefail

prefix=${PREFIX:-/usr/local}

fail() { echo "sound: $*" >&2; exit 1; }

# apt_install installs the base's packages named with apt-get and then puts back what their scripts
# changed outside /usr, /opt and /etc, the trees a build drops (ADR 0152 item 3) and this Feature's
# own directory, since a plugin layer keeps only those and a build refuses any other write (ADR
# 0122 item 5). MICA_PLUGIN_ROOT, empty in a build, is where that root is; the tests set it.
apt_install() {
  local root=${MICA_PLUGIN_ROOT:-} here prune=() p state
  command -v apt-get >/dev/null || fail "the base has no apt-get to install $*"
  here=$(cd "$(dirname "$0")" && pwd)
  for p in proc sys dev usr opt etc tmp run var/tmp var/run var/cache var/log var/lib/apt var/lib/dpkg \
    var/lib/rpm var/lib/dnf var/lib/yum lib/apk/db; do
    prune+=(-path "$root/$p" -o)
  done
  state=$(mktemp -d)
  outside() {
    find "$root/" -xdev \( "${prune[@]}" -path "$here" \) -prune -o \
      -printf '%p\t%y %m %U %G %s %T@ %l\n' | LC_ALL=C sort
  }
  outside >"$state/before"
  cut -f1 "$state/before" >"$state/before.paths"
  tar -cpf "$state/before.tar" --format=posix --no-recursion --verbatim-files-from -P -T "$state/before.paths"
  DEBIAN_FRONTEND=noninteractive apt-get update
  DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "$@"
  outside >"$state/after"
  cut -f1 "$state/after" >"$state/after.paths"
  LC_ALL=C comm -13 "$state/before.paths" "$state/after.paths" | tac | while IFS= read -r p; do
    rm -rf -- "$p"
  done
  LC_ALL=C comm -23 "$state/before" "$state/after" | cut -f1 >"$state/changed"
  if [ -s "$state/changed" ]; then
    tar -xpf "$state/before.tar" -P --no-recursion --verbatim-files-from -T "$state/changed"
  fi
  rm -rf "$state"
}

here=$(cd "$(dirname "$0")" && pwd)
driver=$here/bin/mica-device-driver
[ -f "$driver" ] || fail "$driver is not there; make device-driver builds it"
# With no arguments it says how it is called and exits with 2, which shows that it runs on this base.
rc=0
"$driver" 2>/dev/null || rc=$?
[ "$rc" -eq 2 ] || fail "$driver does not run on this base: exit status $rc"

# With dbus-x11, apt takes no systemd for the bus WirePlumber's package asks for, which nothing here uses.
# pipewire-alsa has the programs that speak ALSA play and record there too.
apt_install pipewire pipewire-alsa wireplumber dbus-x11
version=$(wireplumber --version | awk '$1 == "Linked" { print $NF }')
case $version in
  0.4.*) ;;
  *) fail "the base has WirePlumber $version, and the plugin's configuration is for 0.4, of Debian 12 and Ubuntu 24.04" ;;
esac

mkdir -p "$prefix/bin" "$prefix/lib/mica-sound"
cp -R "$here/mica-sound/." "$prefix/lib/mica-sound/"
install -m 0755 "$driver" "$prefix/lib/mica-sound/"
install -m 0755 "$here"/services/* "$prefix/bin/"
echo "sound: a speaker and a microphone of PipeWire with WirePlumber $version"
