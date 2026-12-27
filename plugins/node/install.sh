#!/usr/bin/env bash
# Installs Node.js from nodejs.org's official Linux build, the archive checked against the release's
# SHASUMS256.txt, under <prefix>/lib/node/<release>, with node, npm, npx and corepack linked from
# <prefix>/bin. curl, and libatomic, which the build links, come from the base's apt where the base
# lacks them.
set -euo pipefail

version=${VERSION:-26}
prefix=${PREFIX:-/usr/local}

fail() { echo "node: $*" >&2; exit 1; }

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

case $version in
  [1-9] | [1-9][0-9]) dir=latest-v$version.x ;;
  [1-9]*.*.*) [[ $version =~ ^[1-9][0-9]*\.[0-9]+\.[0-9]+$ ]] || fail "the version $version is not a major release or a release"; dir=v$version ;;
  *) fail "the version $version is not a major release or a release" ;;
esac
case $(uname -m) in
  x86_64) arch=x64 ;;
  aarch64) arch=arm64 ;;
  *) fail "no official build for $(uname -m)" ;;
esac
needs=()
command -v curl >/dev/null || needs+=(ca-certificates curl)
ldconfig -p 2>/dev/null | grep -q 'libatomic\.so\.1 ' || needs+=(libatomic1)
[ ${#needs[@]} -eq 0 ] || apt_install "${needs[@]}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

base=https://nodejs.org/dist/$dir
curl -fsSL --retry 7 "$base/SHASUMS256.txt" -o "$work/SHASUMS256.txt"
line=$(grep -E "  node-v[0-9]+\.[0-9]+\.[0-9]+-linux-$arch\.tar\.gz$" "$work/SHASUMS256.txt") \
  || fail "$base/SHASUMS256.txt lists no linux-$arch archive"
sum=${line%% *}
archive=${line##* }
release=${archive#node-v}
release=${release%%-linux-*}
curl -fsSL --retry 7 "$base/$archive" -o "$work/$archive"
echo "$sum  $work/$archive" | sha256sum -c --quiet - || fail "$archive does not match its SHA-256 in SHASUMS256.txt"

dest=$prefix/lib/node/$release
mkdir -p "$dest" "$prefix/bin"
tar -xzf "$work/$archive" -C "$dest" --strip-components=1 --no-same-owner
for program in node npm npx corepack; do
  ln -sfn "$dest/bin/$program" "$prefix/bin/$program"
done

echo "node: Node.js $("$prefix/bin/node" --version) at $prefix/bin/node"
