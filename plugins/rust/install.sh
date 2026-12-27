#!/usr/bin/env bash
# Installs a Rust toolchain with rustup, rustup-init checked against the SHA-256 static.rust-lang.org
# publishes beside it, with RUSTUP_HOME <prefix>/rustup and CARGO_HOME <prefix>/cargo, the minimal
# profile with rustfmt and clippy, and the base's gcc and libc6-dev, which cargo links with, and
# curl where the base lacks it, from its apt. Cargo's registry and git caches under CARGO_HOME are
# writable by every user, as /tmp is.
set -euo pipefail

version=${VERSION:-1.100.1}
prefix=${PREFIX:-/usr/local}

fail() { echo "rust: $*" >&2; exit 1; }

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

[[ $version =~ ^1\.[0-9]+\.[0-9]+$ ]] || fail "the version $version is not a Rust release"
case $(uname -m) in
  x86_64) target=x86_64-unknown-linux-gnu ;;
  aarch64) target=aarch64-unknown-linux-gnu ;;
  *) fail "no rustup-init for $(uname -m)" ;;
esac
needs=(gcc libc6-dev)
command -v curl >/dev/null || needs+=(ca-certificates curl)
apt_install "${needs[@]}"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

url=https://static.rust-lang.org/rustup/dist/$target/rustup-init
curl -fsSL --retry 7 "$url" -o "$work/rustup-init"
curl -fsSL --retry 7 "$url.sha256" -o "$work/rustup-init.sha256"
sum=$(awk '{print $1}' "$work/rustup-init.sha256")
[[ $sum =~ ^[0-9a-f]{64}$ ]] || fail "static.rust-lang.org's SHA-256 of rustup-init is not a digest"
echo "$sum  $work/rustup-init" | sha256sum -c --quiet - || fail "rustup-init does not match its SHA-256"
chmod +x "$work/rustup-init"

export RUSTUP_HOME=$prefix/rustup CARGO_HOME=$prefix/cargo
HOME=$work "$work/rustup-init" -y --no-modify-path --profile minimal --default-toolchain "$version" \
  --component rustfmt --component clippy
mkdir -p "$CARGO_HOME/registry" "$CARGO_HOME/git"
chmod 1777 "$CARGO_HOME/registry" "$CARGO_HOME/git"
echo "rust: $("$CARGO_HOME/bin/rustc" --version) at $CARGO_HOME/bin"
