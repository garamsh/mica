#!/usr/bin/env bash
# install-test.sh runs the node Feature's install.sh against stand-ins of nodejs.org (an archive
# and its SHASUMS256.txt), apt-get and ldconfig. It checks the release kept under
# <prefix>/lib/node/<release> and linked from <prefix>/bin, the URLs fetched for a major release and
# for a release, that libatomic is asked of apt only where the base lacks it, and that a version
# that is neither, an archive that does not match its SHA-256 and a release the SHASUMS256.txt does
# not list fail the install, and the Feature's members.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

# ldconfig lists libatomic unless NO_LIBATOMIC is set.
# shellcheck disable=SC2016 # the stand-in expands it when it runs
printf '#!/bin/sh\n[ -n "${NO_LIBATOMIC:-}" ] || echo "\tlibatomic.so.1 (libc6,x86-64) => /lib/libatomic.so.1"\n' >"$work/bin/ldconfig"
chmod +x "$work/bin/ldconfig"

# release serves the archive of the release $1 under the directory $2 of nodejs.org/dist.
release() {
  local name=node-v$1-linux-x64 d
  d=$(mktemp -d "$work/release.XXXX")
  for program in node npm npx corepack; do script "$d/$name/bin/$program" "v$1 $program"; done
  tar -czf "$d/$name.tar.gz" -C "$d" "$name"
  serve "https://nodejs.org/dist/$2/$name.tar.gz" "$d/$name.tar.gz"
  printf '%s  %s\n%s  node-v%s-darwin-arm64.tar.gz\n' "$(sha256 "$d/$name.tar.gz")" "$name.tar.gz" "$(sha256 "$d/$name.tar.gz")" "$1" >"$d/SHASUMS256.txt"
  serve "https://nodejs.org/dist/$2/SHASUMS256.txt" "$d/SHASUMS256.txt"
}
release 26.15.1 latest-v26.x
release 26.9.0 v26.9.0

p=$(run)
for program in node npm npx corepack; do
  [ "$("$p/bin/$program")" = "v26.15.1 $program" ] || fail "$p/bin/$program is not the release's"
  [ "$(readlink "$p/bin/$program")" = "$p/lib/node/26.15.1/bin/$program" ] || fail "$p/bin/$program does not link to the release"
done
[ "$(cat "$work/log.curl")" = $'https://nodejs.org/dist/latest-v26.x/SHASUMS256.txt\nhttps://nodejs.org/dist/latest-v26.x/node-v26.15.1-linux-x64.tar.gz' ] \
  || fail "the major release fetched $(cat "$work/log.curl")"
[ ! -s "$work/log.apt" ] || fail "apt-get ran on a base with libatomic: $(cat "$work/log.apt")"

p=$(run VERSION=26.9.0 NO_LIBATOMIC=1)
[ "$("$p/bin/node")" = "v26.9.0 node" ] || fail "the pinned release is not the one installed"
grep -q '^https://nodejs.org/dist/v26.9.0/node-v26.9.0-linux-x64.tar.gz$' "$work/log.curl" || fail "the release fetched $(cat "$work/log.curl")"
[ "$(cat "$work/log.apt")" = $'update\ninstall -y --no-install-recommends libatomic1' ] || fail "a base without libatomic ran apt-get as $(cat "$work/log.apt")"

must_fail "a version that is neither a major release nor a release" VERSION='26;rm'
must_fail "a release nodejs.org does not serve" VERSION=25.0.0
# Another release's archive, which installs when its SHA-256 is not checked.
serve https://nodejs.org/dist/v26.9.0/node-v26.9.0-linux-x64.tar.gz "$work/serve/https___nodejs.org_dist_latest-v26.x_node-v26.15.1-linux-x64.tar.gz"
must_fail "an archive that does not match its SHA-256" VERSION=26.9.0
check_feature version

echo "install-test: the node Feature installed a major release's latest and a pinned release, asked apt for libatomic only where it was missing, and refused a bad version, a missing release and a mismatched archive"
