#!/usr/bin/env bash
# Installs Docker Engine, its CLI, containerd, Buildx and Compose from Docker's apt repository for
# a Debian or Ubuntu base, as Docker's install guide does, with the repository's key checked
# against Docker's published fingerprint. The repository is named to apt for this install only,
# so the layer's /etc/apt names no source the workspace's apt would read. The plugin's service is
# <prefix>/bin/mica-docker, which mounts the cgroup v2 hierarchy where it is missing and runs
# dockerd; dockerd makes /var/lib/docker on the workspace's root disk when it starts. iptables and
# ip6tables are the legacy x_tables ones, which the guest kernel carries, not the nf_tables ones.
set -euo pipefail

# Docker's release key, https://docs.docker.com/engine/install/debian/.
fingerprint=9DC858229FC7DD38854AE2D88D81803C0EBFCD88
prefix=${PREFIX:-/usr/local}

fail() { echo "docker: $*" >&2; exit 1; }

# apt_install installs the base's packages named with apt-get and then puts back what their scripts
# changed outside /usr, /opt and /etc, the trees a build drops (ADR 0152 item 3) and this Feature's
# own directory, since a plugin layer keeps only those and a build refuses any other write (ADR
# 0122 item 5). apt_options are given to each apt-get call. MICA_PLUGIN_ROOT, empty in a build, is
# where that root is; the tests set it.
apt_options=()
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
  DEBIAN_FRONTEND=noninteractive apt-get "${apt_options[@]}" update
  DEBIAN_FRONTEND=noninteractive apt-get "${apt_options[@]}" install -y --no-install-recommends "$@"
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

command -v apt-get >/dev/null || fail "the base has no apt-get; the docker plugin installs Docker's Debian or Ubuntu packages"
# shellcheck source=/dev/null
. "${MICA_PLUGIN_ROOT:-}/etc/os-release"
case ${ID:-} in
  debian | ubuntu) ;;
  *) fail "the base is ${ID:-unknown}, not Debian or Ubuntu" ;;
esac
[ -n "${VERSION_CODENAME:-}" ] || fail "the base's os-release has no VERSION_CODENAME"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

apt_install ca-certificates curl gpg

# gpg keeps its state in a home of its own, since a build refuses a write into root's.
export GNUPGHOME=$work/gnupg
mkdir -m 0700 "$GNUPGHOME"
curl -fsSL --retry 7 "https://download.docker.com/linux/$ID/gpg" -o "$work/docker.asc"
got=$(gpg --show-keys --with-colons "$work/docker.asc" | awk -F: '$1 == "pub" { p = 1; next } p && $1 == "fpr" { print $10; exit }')
[ "$got" = "$fingerprint" ] || fail "the key at download.docker.com is $got, not Docker's $fingerprint"
gpg --dearmor <"$work/docker.asc" >"$work/docker.gpg"
# apt reads the keyring and the sources as its own unprivileged user.
chmod 0755 "$work"
chmod 0644 "$work/docker.gpg"
arch=$(dpkg --print-architecture)
# The base's own sources and Docker's, which apt reads from a directory of this install's.
mkdir "$work/sources"
for f in "${MICA_PLUGIN_ROOT:-}"/etc/apt/sources.list.d/*; do
  [ -e "$f" ] && ln -s "$f" "$work/sources/"
done
echo "deb [arch=$arch signed-by=$work/docker.gpg] https://download.docker.com/linux/$ID $VERSION_CODENAME stable" >"$work/sources/docker.list"
apt_options=(-o "Dir::Etc::sourceparts=$work/sources")
apt_install docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin
update-alternatives --set iptables /usr/sbin/iptables-legacy
update-alternatives --set ip6tables /usr/sbin/ip6tables-legacy
mkdir -p "$prefix/bin"
install -m 0755 "$(cd "$(dirname "$0")" && pwd)/mica-docker" "$prefix/bin/mica-docker"
echo "docker: $(dockerd --version)"
