#!/usr/bin/env bash
# repository-inputs-test.sh checks packaging/repository-inputs.sh against a store of files read
# through file:// addresses: the packages of the releases that are not pre-releases, a file whose
# content is not the index's sum, a sum SHA256SUMS does not list, a SHA256SUMS the release did not
# sign, a name two releases share, a store with no such release, and the packages an earlier run
# kept, all, some, damaged ones and none. A curl that logs each address shows what was downloaded,
# and a cosign that compares a file standing for the signature stands for the verification.
set -euo pipefail
# The output is listed by a glob, whose order is the locale's collation: C, so the expectation
# below holds on a host in any locale, as on the runner.
export LC_ALL=C

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/repository-inputs.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "repository-inputs-test: $*" >&2; exit 1; }

# A bundle here is the identity and the sum of the file it signs; cosign compares both.
mkdir "$work/bin"
REAL_CURL=$(command -v curl)
export REAL_CURL URLS=$work/urls
cat >"$work/bin/curl" <<'STUB'
#!/usr/bin/env bash
for a in "$@"; do case "$a" in file://*) echo "$a" >>"$URLS" ;; esac; done
exec "$REAL_CURL" "$@"
STUB
cat >"$work/bin/cosign" <<'STUB'
#!/usr/bin/env bash
while [ "$#" -gt 1 ]; do
  case "$1" in
    --bundle) bundle=$2; shift ;;
    --certificate-identity) identity=$2; shift ;;
    --certificate-oidc-issuer) shift ;;
  esac
  shift
done
[ "$(cat "$bundle")" = "$identity $(sha256sum "$1" | cut -d' ' -f1)" ]
STUB
chmod +x "$work/bin/curl" "$work/bin/cosign"
export PATH=$work/bin:$PATH RELEASE_IDENTITY=https://example.test/release.yml

# sign <release dir> <version>: the bundle of its SHA256SUMS as that version's release signs it.
sign() { echo "$RELEASE_IDENTITY@refs/tags/$2 $(sha256sum "$1/SHA256SUMS" | cut -d' ' -f1)" >"$1/SHA256SUMS.sigstore.json"; }

# release <store> <version> <deb content> <prerelease>: a release of a .deb, an .rpm and a file that
# is no package, with its SHA256SUMS, and its entry in <store>/entries.
release() {
  local d=$1/$2
  mkdir -p "$d"
  printf '%s' "$3" >"$d/a_$2_amd64.deb"
  printf 'rpm-%s' "$2" >"$d/a-$2.rpm"
  printf 'x' >"$d/mica.asc"
  (cd "$d" && sha256sum "a_$2_amd64.deb" "a-$2.rpm" mica.asc >SHA256SUMS)
  sign "$d" "$2"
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

# packages: the .deb and .rpm addresses downloaded since the log was last emptied, their names only.
packages() { grep -E '\.(deb|rpm)$' "$URLS" | sed 's|.*/||' | sort | tr '\n' ' '; }
# same <dir>: the files of <dir> are those of the first run.
same() { diff -r "$work/out" "$1" >/dev/null || fail "$1 is not the packages of the first run"; }

# every package kept: none downloaded
cp -r "$work/out" "$work/kept"
: >"$URLS"
"$tool" "file://$s" "$work/all" "$work/kept" 2>"$work/log"
[ -z "$(packages)" ] || fail "kept packages were downloaded: $(packages)"
grep -q ': 0 downloaded, 4 kept' "$work/log" || fail "the log does not count what was kept"
same "$work/all"

# one release added: only its packages downloaded
cp -r "$work/out" "$work/kept2"
rm "$work/kept2/a-v0.2.0.rpm" "$work/kept2/a_v0.2.0_amd64.deb"
: >"$URLS"
"$tool" "file://$s" "$work/some" "$work/kept2" 2>/dev/null
[ "$(packages)" = "a-v0.2.0.rpm a_v0.2.0_amd64.deb " ] || fail "not the added release's packages alone: $(packages)"
same "$work/some"

# a damaged kept file is refused and downloaded
cp -r "$work/out" "$work/kept3"
printf 'damaged' >"$work/kept3/a_v0.1.0_amd64.deb"
: >"$URLS"
"$tool" "file://$s" "$work/damaged" "$work/kept3" 2>"$work/log"
[ "$(packages)" = "a_v0.1.0_amd64.deb " ] || fail "a damaged kept file was not downloaded alone: $(packages)"
grep -q 'the kept a_v0.1.0_amd64.deb is .*it is not used' "$work/log" || fail "the refusal is not in the log"
same "$work/damaged"

# an empty kept folder, or one that does not exist
mkdir "$work/kept4"
"$tool" "file://$s" "$work/empty" "$work/kept4" 2>/dev/null
same "$work/empty"
"$tool" "file://$s" "$work/absent" "$work/nowhere" 2>/dev/null
same "$work/absent"

# a SHA256SUMS the release of its version did not sign
cp "$s/v0.1.0/SHA256SUMS.sigstore.json" "$work/bundle"
sign "$s/v0.1.0" v0.2.0
"$tool" "file://$s" "$work/bad0" 2>/dev/null && fail "a SHA256SUMS another release signed was taken"
cp "$work/bundle" "$s/v0.1.0/SHA256SUMS.sigstore.json"

# a file that is not the one the index lists
printf 'changed' >"$s/v0.1.0/a_v0.1.0_amd64.deb"
"$tool" "file://$s" "$work/bad1" 2>/dev/null && fail "a file whose sum is not the index's was taken"
printf 'one' >"$s/v0.1.0/a_v0.1.0_amd64.deb"

# an index whose sum the release's SHA256SUMS does not list
cp "$s/v0.1.0/SHA256SUMS" "$work/sums"
printf '' >"$s/v0.1.0/SHA256SUMS"
sign "$s/v0.1.0" v0.1.0
"$tool" "file://$s" "$work/bad2" 2>/dev/null && fail "a sum SHA256SUMS does not list was taken"
cp -r "$work/out" "$work/kept5"
"$tool" "file://$s" "$work/bad5" "$work/kept5" 2>/dev/null && fail "a kept file SHA256SUMS does not list was taken"
cp "$work/sums" "$s/v0.1.0/SHA256SUMS"
sign "$s/v0.1.0" v0.1.0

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
