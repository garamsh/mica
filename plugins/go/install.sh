#!/usr/bin/env bash
# Installs Go from go.dev's official Linux archive, checked against the SHA-256 go.dev publishes
# beside it, as <prefix>/go, with go and gofmt linked from <prefix>/bin; curl comes from the base's
# apt where the base lacks it. GOPATH stays the user's default, ~/go, since a plugin layer keeps
# nothing in a home (ADR 0152 item 3).
set -euo pipefail

version=${VERSION:-1.27.5}
prefix=${PREFIX:-/usr/local}

fail() { echo "go: $*" >&2; exit 1; }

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

[[ $version =~ ^1\.[0-9]+(\.[0-9]+)?((rc|beta)[0-9]+)?$ ]] || fail "the version $version is not a Go release"
case $(uname -m) in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) fail "no official archive for $(uname -m)" ;;
esac
command -v curl >/dev/null || apt_install ca-certificates curl

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

archive=go$version.linux-$arch.tar.gz
curl -fsSL --retry 7 "https://dl.google.com/go/$archive" -o "$work/$archive"
curl -fsSL --retry 7 "https://dl.google.com/go/$archive.sha256" -o "$work/$archive.sha256"
sum=$(tr -d '[:space:]' <"$work/$archive.sha256")
[[ $sum =~ ^[0-9a-f]{64}$ ]] || fail "go.dev's SHA-256 of $archive is not a digest"
echo "$sum  $work/$archive" | sha256sum -c --quiet - || fail "$archive does not match go.dev's SHA-256"

rm -rf "$prefix/go"
mkdir -p "$prefix/bin"
tar -xzf "$work/$archive" -C "$prefix" --no-same-owner
for program in go gofmt; do
  ln -sfn "$prefix/go/bin/$program" "$prefix/bin/$program"
done
# go version would write telemetry into root's home, so the release is read from the tree.
echo "go: $(head -n 1 "$prefix/go/VERSION") at $prefix/bin/go"
