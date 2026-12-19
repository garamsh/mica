#!/usr/bin/env bash
# install-test.sh runs the go Feature's install.sh against stand-ins of go.dev's download (an
# archive and its .sha256). It checks the release kept as <prefix>/go and linked from
# <prefix>/bin, the URLs fetched for the default and a pinned release, and that a version that is
# no Go release, an archive that does not match its SHA-256 and a release not served fail the
# install, and the Feature's members.
set -euo pipefail
feature=$(cd "$(dirname "$0")" && pwd)
# shellcheck source=../install-test-lib.sh
. "$feature/../install-test-lib.sh"

# release serves go.dev's archive of the release $1 and its SHA-256.
release() {
  local d
  d=$(mktemp -d "$work/release.XXXX")
  script "$d/go/bin/go" "go$1 go"
  script "$d/go/bin/gofmt" "go$1 gofmt"
  echo "go$1" >"$d/go/VERSION"
  tar -czf "$d/a.tar.gz" -C "$d" go
  serve "https://dl.google.com/go/go$1.linux-amd64.tar.gz" "$d/a.tar.gz"
  sha256 "$d/a.tar.gz" >"$d/a.sha256"
  serve "https://dl.google.com/go/go$1.linux-amd64.tar.gz.sha256" "$d/a.sha256"
}
release 1.27.5
release 1.26.2

p=$(run)
for program in go gofmt; do
  [ "$("$p/bin/$program")" = "go1.27.5 $program" ] || fail "$p/bin/$program is not the release's"
  [ "$(readlink "$p/bin/$program")" = "$p/go/bin/$program" ] || fail "$p/bin/$program does not link to the release"
done
[ "$(cat "$work/log.curl")" = $'https://dl.google.com/go/go1.27.5.linux-amd64.tar.gz\nhttps://dl.google.com/go/go1.27.5.linux-amd64.tar.gz.sha256' ] \
  || fail "the default fetched $(cat "$work/log.curl")"
p=$(run VERSION=1.26.2)
[ "$("$p/bin/go")" = "go1.26.2 go" ] || fail "the pinned release is not the one installed"

must_fail "a version that is no Go release" VERSION='1.27;rm'
must_fail "a release go.dev does not serve" VERSION=1.25.0
# Another release's archive, which installs when its SHA-256 is not checked.
serve https://dl.google.com/go/go1.26.2.linux-amd64.tar.gz "$work/serve/https___dl.google.com_go_go1.27.5.linux-amd64.tar.gz"
must_fail "an archive that does not match its SHA-256" VERSION=1.26.2
check_feature version

echo "install-test: the go Feature installed the default and a pinned release, and refused a bad version, a missing release and a mismatched archive"
