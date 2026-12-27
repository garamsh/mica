#!/usr/bin/env bash
# Installs Claude Code with Anthropic's official installer and keeps the binary it installed under
# the prefix. The installer installs into a home, which a plugin layer does not keep (ADR 0152 item
# 3), so it runs with a home of its own under the scratch tree /tmp, and the binary is copied out of
# it unchanged. The layer is read-only in the VM, so the Feature turns the auto-updater off.
set -euo pipefail

version=${VERSION:-stable}
prefix=${PREFIX:-/usr/local}

fail() { echo "claude-code: $*" >&2; exit 1; }

case $version in
  '' | *[!0-9A-Za-z.+-]*) fail "the version $version is not stable, latest or a release" ;;
esac
command -v curl >/dev/null || fail "the base needs curl, which the official installer downloads with"

home=$(mktemp -d)
trap 'rm -rf "$home"' EXIT
curl -fsSL --retry 7 https://claude.ai/install.sh -o "$home/install.sh"
HOME=$home bash "$home/install.sh" "$version"

installed=$(readlink -f "$home/.local/bin/claude") || fail "the installer left no $home/.local/bin/claude"
release=$(HOME=$home "$installed" --version | awk '{print $1}')
case $release in
  '' | *[!0-9A-Za-z.+-]*) fail "the installed binary reports the release '$release'" ;;
esac
case $version in
  stable | latest) ;;
  *) [ "$release" = "$version" ] || fail "the installer was asked for $version and installed $release" ;;
esac
dest=$prefix/lib/claude-code/$release
mkdir -p "$dest" "$prefix/bin"
cp "$installed" "$dest/claude"
chmod 0755 "$dest/claude"
ln -sfn "$dest/claude" "$prefix/bin/claude"
echo "claude-code: Claude Code $release at $prefix/bin/claude"
