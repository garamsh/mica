#!/usr/bin/env bash
# Installs OpenAI's Codex CLI from its official GitHub release: the statically linked musl binary
# the release carries for the architecture, as the project's README installs it, kept unchanged
# under the prefix. It needs no Node, which the npm package's launcher would.
set -euo pipefail

version=${VERSION:-latest}
prefix=${PREFIX:-/usr/local}

fail() { echo "codex: $*" >&2; exit 1; }

case $version in
  '' | *[!0-9A-Za-z.+-]*) fail "the version $version is not latest or a release" ;;
esac
case $(uname -m) in
  x86_64 | amd64) arch=x86_64 ;;
  aarch64 | arm64) arch=aarch64 ;;
  *) fail "Codex publishes no Linux binary for $(uname -m)" ;;
esac
command -v curl >/dev/null || fail "the base needs curl"
command -v tar >/dev/null || fail "the base needs tar"

asset=codex-$arch-unknown-linux-musl
if [ "$version" = latest ]; then
  url=https://github.com/openai/codex/releases/latest/download/$asset.tar.gz
else
  url=https://github.com/openai/codex/releases/download/rust-v$version/$asset.tar.gz
fi

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL --retry 7 "$url" -o "$work/codex.tar.gz"
tar -xzf "$work/codex.tar.gz" -C "$work" "$asset"
release=$(HOME=$work CODEX_HOME=$work/.codex "$work/$asset" --version | awk '{print $NF}')
case $release in
  '' | *[!0-9A-Za-z.+-]*) fail "the release binary reports the release '$release'" ;;
esac
[ "$version" = latest ] || [ "$release" = "$version" ] || fail "the release $version holds a binary that reports $release"
dest=$prefix/lib/codex/$release
mkdir -p "$dest" "$prefix/bin"
cp "$work/$asset" "$dest/codex"
chmod 0755 "$dest/codex"
ln -sfn "$dest/codex" "$prefix/bin/codex"
echo "codex: Codex CLI $release at $prefix/bin/codex"
