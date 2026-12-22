#!/usr/bin/env bash
# repository-inputs-test.sh checks packaging/repository-inputs.sh against a store of files read
# through file:// addresses: the packages of the releases that are not pre-releases, a file whose
# content is not the index's sum, a sum SHA256SUMS does not list, a name two releases share, and a
# store with no such release.
set -euo pipefail
# The output is listed by a glob, whose order is the locale's collation: C, so the expectation
# below holds on a host in any locale, as on the runner.
export LC_ALL=C

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/repository-inputs.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "repository-inputs-test: $*" >&2; exit 1; }

# release <store> <version> <deb content> <prerelease>: a release of a .deb, an .rpm and a file that
# is no package, with its SHA256SUMS, and its entry in <store>/entries.
release() {
  local d=$1/$2
  mkdir -p "$d"
  printf '%s' "$3" >"$d/a_$2_amd64.deb"
  printf 'rpm-%s' "$2" >"$d/a-$2.rpm"
  printf 'x' >"$d/mica.asc"
  (cd "$d" && sha256sum "a_$2_amd64.deb" "a-$2.rpm" mica.asc >SHA256SUMS)
  jq -n --arg v "$2" --argjson pre "$4" --rawfile sums "$d/SHA256SUMS" \
    '{version: $v, prerelease: $pre, commit: "c", files: ($sums | split("\n") | map(select(. != "") | split("  ") | {name: .[1], size: 1, sha256: .[0]}))}' >>"$1/entries"
}
index() { jq -s '{releases: .}' "$1/entries" >"$1/index.json"; }

s=$work/store
mkdir -p "$s"
release "$s" v0.1.0 one false
release "$s" v0.2.0-rc.1 two true
release "$s" v0.2.0 three false
index "$s"
"$tool" "file://$s" "$work/out" 2>/dev/null
got=$(cd "$work/out" && printf "%s " *)
[ "$got" = "a-v0.1.0.rpm a-v0.2.0.rpm a_v0.1.0_amd64.deb a_v0.2.0_amd64.deb " ] \
  || fail "the packages of the two releases that are not pre-releases are not alone in the output: $got"

# a file that is not the one the index lists
printf 'changed' >"$s/v0.1.0/a_v0.1.0_amd64.deb"
"$tool" "file://$s" "$work/bad1" 2>/dev/null && fail "a file whose sum is not the index's was taken"
printf 'one' >"$s/v0.1.0/a_v0.1.0_amd64.deb"

# an index whose sum the release's SHA256SUMS does not list
cp "$s/v0.1.0/SHA256SUMS" "$work/sums"
printf '' >"$s/v0.1.0/SHA256SUMS"
"$tool" "file://$s" "$work/bad2" 2>/dev/null && fail "a sum SHA256SUMS does not list was taken"
cp "$work/sums" "$s/v0.1.0/SHA256SUMS"

# no release that is not a pre-release
s2=$work/store2
mkdir -p "$s2"
release "$s2" v0.1.0-rc.1 one true
index "$s2"
"$tool" "file://$s2" "$work/bad3" 2>/dev/null && fail "a store of pre-releases gave packages"

# a name two releases share
s3=$work/store3
mkdir -p "$s3"
release "$s3" v0.1.0 one false
release "$s3" v0.2.0 two false
sed -i 's/a-v0.2.0.rpm/a-v0.1.0.rpm/' "$s3/entries"
index "$s3"
"$tool" "file://$s3" "$work/bad4" 2>/dev/null && fail "a name two releases share was taken"
echo "repository-inputs-test: ok"
