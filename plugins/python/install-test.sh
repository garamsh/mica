#!/usr/bin/env bash
# install-test.sh runs the python Feature's install.sh against stand-ins of python-build-standalone's
# release (an install_only archive and the release's SHA256SUMS). It checks the build kept under
# <prefix>/lib/python/<version> and linked from <prefix>/bin, the URLs fetched for the default and a
# pinned version, and that a version not of the form <CPython release>+<release date>, an archive
# that does not match its SHA-256 and a build the SHA256SUMS does not list fail the install, and the
# Feature's members.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

base=https://github.com/astral-sh/python-build-standalone/releases/download
# release serves the install_only archive of CPython $1 of the release $2 and the release's sums.
release() {
  local name=cpython-$1+$2-x86_64-unknown-linux-gnu-install_only.tar.gz minor=${1%.*} d
  d=$(mktemp -d "$work/release.XXXX")
  for program in python3 "python$minor" pip3; do script "$d/python/bin/$program" "$1 $program"; done
  tar -czf "$d/a.tar.gz" -C "$d" python
  serve "$base/$2/cpython-$1%2B$2-x86_64-unknown-linux-gnu-install_only.tar.gz" "$d/a.tar.gz"
  printf '%s  %s\n%s  %s\n' "$(sha256 "$d/a.tar.gz")" "${name%.tar.gz}.tar.zst" "$(sha256 "$d/a.tar.gz")" "$name" >"$d/SHA256SUMS"
  serve "$base/$2/SHA256SUMS" "$d/SHA256SUMS"
}
release 3.14.11 20261215
release 3.13.18 20261101

p=$(run)
for link in python3:python3 python:python3 python3.14:python3.14 pip3:pip3 pip:pip3; do
  [ "$("$p/bin/${link%%:*}")" = "3.14.11 ${link#*:}" ] || fail "$p/bin/${link%%:*} is not the build's ${link#*:}"
done
[ "$(readlink "$p/bin/python3")" = "$p/lib/python/3.14.11/bin/python3" ] || fail "$p/bin/python3 does not link to the build"
[ "$(cat "$work/log.curl")" = "$base/20261215/SHA256SUMS"$'\n'"$base/20261215/cpython-3.14.11%2B20261215-x86_64-unknown-linux-gnu-install_only.tar.gz" ] \
  || fail "the default fetched $(cat "$work/log.curl")"
p=$(run VERSION=3.13.18+20261101)
[ "$("$p/bin/python")" = "3.13.18 python3" ] || fail "the pinned version is not the one installed"

must_fail "a version without its release date" VERSION=3.13.18
must_fail "a build the release does not list" VERSION=3.12.1+20261101
# Another build's archive, which installs when its SHA-256 is not checked.
serve "$base/20261101/cpython-3.13.18%2B20261101-x86_64-unknown-linux-gnu-install_only.tar.gz" \
  "$work/serve/$(echo "$base/20261215/cpython-3.14.11%2B20261215-x86_64-unknown-linux-gnu-install_only.tar.gz" | tr '/:' '__')"
must_fail "an archive that does not match its SHA-256" VERSION=3.13.18+20261101
check_feature version

echo "install-test: the python Feature installed the default and a pinned build, and refused a version without its release date, a build not listed and a mismatched archive"
