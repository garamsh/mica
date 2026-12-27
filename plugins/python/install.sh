#!/usr/bin/env bash
# Installs CPython from python-build-standalone's release, the build uv installs, the install_only
# archive checked against the release's SHA256SUMS, under <prefix>/lib/python/<version>, with
# python3, python, pip3 and pip linked from <prefix>/bin. The build is self-contained; only curl,
# where the base lacks it, comes from the base's apt.
set -euo pipefail

version=${VERSION:-3.14.11+20261215}
prefix=${PREFIX:-/usr/local}

fail() { echo "python: $*" >&2; exit 1; }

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

[[ $version =~ ^(3\.[0-9]+)\.[0-9]+\+([0-9]{8})$ ]] || fail "the version $version is not <CPython release>+<release date>"
minor=${BASH_REMATCH[1]}
release=${BASH_REMATCH[2]}
case $(uname -m) in
  x86_64) target=x86_64-unknown-linux-gnu ;;
  aarch64) target=aarch64-unknown-linux-gnu ;;
  *) fail "no build for $(uname -m)" ;;
esac
command -v curl >/dev/null || apt_install ca-certificates curl

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

base=https://github.com/astral-sh/python-build-standalone/releases/download/$release
archive=cpython-$version-$target-install_only.tar.gz
curl -fsSL --retry 7 "$base/SHA256SUMS" -o "$work/SHA256SUMS"
line=$(grep -E "^[0-9a-f]{64}  ${archive//+/\\+}$" "$work/SHA256SUMS") || fail "the release $release's SHA256SUMS lists no $archive"
curl -fsSL --retry 7 "$base/${archive//+/%2B}" -o "$work/$archive"
echo "${line%% *}  $work/$archive" | sha256sum -c --quiet - || fail "$archive does not match its SHA-256 in SHA256SUMS"

dest=$prefix/lib/python/${version%%+*}
mkdir -p "$dest" "$prefix/bin"
tar -xzf "$work/$archive" -C "$dest" --strip-components=1 --no-same-owner
for link in python3:python3 python:python3 "python$minor:python$minor" pip3:pip3 pip:pip3; do
  ln -sfn "$dest/bin/${link#*:}" "$prefix/bin/${link%%:*}"
done
echo "python: $("$prefix/bin/python3" --version) at $prefix/bin/python3"
