#!/usr/bin/env bash
# repository-upload.sh puts the repositories packaging/repository.sh built in <dir> under
# <prefix>/apt/ of the release store, and appends the public address of each file it puts to
# <urls file>.
#
#   repository-upload.sh <dir> <urls file>
#
# A package file is not put when the store serves it already, which is told without reading it: the
# published index lists its SHA-256, under the signature of the key in <dir>/mica.gpg, and the store
# answers its size. Any other package file is read from the public address and compared, and put
# unless it is the same (ADR 0239). The size alone does not tell: an rpm signed again with another
# key keeps it. An index that cannot be read or unpacked, or that another key signed, lists nothing.
# The packages go first, then the indexes, and the signed file of each repository, which makes it
# current, after the files it names.
#
# STORE (the public address of the releases, <address>/<prefix>), RELEASES_ENDPOINT,
# RELEASES_BUCKET, RELEASES_PREFIX and the AWS_ variables of a key that may write are the
# environment.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: repository-upload.sh <dir> <urls file>" >&2
  exit 2
fi
: "${STORE:?repository: STORE is not set}"
: "${RELEASES_ENDPOINT:?repository: RELEASES_ENDPOINT is not set}"
: "${RELEASES_BUCKET:?repository: RELEASES_BUCKET is not set}"
: "${RELEASES_PREFIX:?repository: RELEASES_PREFIX is not set}"
if [ -z "${AWS_ACCESS_KEY_ID:-}" ] || [ -z "${AWS_SECRET_ACCESS_KEY:-}" ]; then
  echo "repository: the environment releases lacks the secrets RELEASES_ACCESS_KEY_ID and RELEASES_SECRET_ACCESS_KEY" >&2
  exit 1
fi
urls=$(realpath -m "$2")
cd "$1"
keyring=$PWD/mica.gpg
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

aws configure set default.s3.addressing_style path
aws configure set default.s3.max_concurrent_requests 4
aws configure set default.s3.multipart_threshold 64MB
aws configure set default.s3.multipart_chunksize 64MB

# get <file> <dest>: the published <prefix>/apt/<file>.
get() { curl -fsS --retry 3 -o "$2" "$STORE/apt/$1"; }
# is <file> <sha256>
is() { [ "$(sha256sum "$1" | cut -d' ' -f1)" = "$2" ]; }

# listed_deb prints "<sha256> deb/<name>" for each package of the published apt repository.
listed_deb() {
  local sum
  get deb/InRelease "$work/InRelease" || return 1
  gpgv --keyring "$keyring" --output "$work/Release" "$work/InRelease" 2>/dev/null || return 1
  sum=$(awk '/^[^ ]/ { s = ($0 == "SHA256:") } s && $3 == "Packages" { print $1 }' "$work/Release")
  get deb/Packages "$work/Packages" || return 1
  is "$work/Packages" "$sum" || return 1
  awk '$1 == "Filename:" { n = $2; sub(/^\.\//, "", n) }
       $1 == "SHA256:" { h = $2 }
       /^$/ { if (n != "" && h != "") print h, "deb/" n; n = h = "" }
       END { if (n != "" && h != "") print h, "deb/" n }' "$work/Packages"
}

# listed_rpm prints "<sha256> rpm/<name>" for each package of the published dnf repository.
listed_rpm() {
  local sum href
  get rpm/repodata/repomd.xml "$work/repomd.xml" || return 1
  get rpm/repodata/repomd.xml.asc "$work/repomd.xml.asc" || return 1
  gpgv --keyring "$keyring" "$work/repomd.xml.asc" "$work/repomd.xml" 2>/dev/null || return 1
  read -r sum href < <(awk '/<data type="primary">/ { p = 1 }
    p && /<checksum / { h = $0; sub(/^[^>]*>/, "", h); sub(/<.*/, "", h) }
    p && /<location href="/ { n = $0; sub(/.*href="/, "", n); sub(/".*/, "", n); print h, n; exit }' "$work/repomd.xml") || return 1
  get "rpm/$href" "$work/primary.xml.gz" || return 1
  is "$work/primary.xml.gz" "$sum" || return 1
  gzip -dc "$work/primary.xml.gz" >"$work/primary.xml" || return 1
  awk '/<checksum [^>]*pkgid="YES"/ { h = $0; sub(/^[^>]*>/, "", h); sub(/<.*/, "", h) }
    /<location href="/ { n = $0; sub(/.*href="/, "", n); sub(/".*/, "", n); if (h != "") print h, "rpm/" n; h = "" }' "$work/primary.xml"
}

: >"$work/listed"
for repo in deb rpm; do
  if "listed_$repo" >"$work/$repo.listed"; then
    cat "$work/$repo.listed" >>"$work/listed"
    echo "repository: the published $repo index lists $(wc -l <"$work/$repo.listed") package(s)"
  else
    echo "repository: the published $repo index cannot be used; its packages are compared"
  fi
done

# put <file> <cache-control>: the file at <prefix>/apt/<file>.
put() {
  aws s3 cp --endpoint-url "$RELEASES_ENDPOINT" --only-show-errors --cache-control "$2" \
    "$1" "s3://$RELEASES_BUCKET/$RELEASES_PREFIX/apt/$1"
  echo "repository: uploaded $RELEASES_PREFIX/apt/$1"
  echo "$STORE/apt/$1" >>"$urls"
}

# size <file>: the size the store answers for it, or nothing.
size() {
  curl -fsSI --retry 3 "$STORE/apt/$1" 2>/dev/null | tr -d '\r' |
    awk -F': *' 'tolower($1) == "content-length" { n = $2 } END { print n }' || true
}

package() {
  local sum
  sum=$(sha256sum "$1" | cut -d' ' -f1)
  if grep -Fxq "$sum $1" "$work/listed" && [ "$(size "$1")" = "$(stat -c %s "$1")" ]; then
    echo "repository: $1 is served already, as the index lists it"
  elif curl -fs --retry 3 "$STORE/apt/$1" | cmp -s - "$1"; then
    echo "repository: $1 is served already, read and compared"
  else
    put "$1" 'public, max-age=31536000, immutable'
  fi
}

short='public, max-age=60'
for f in deb/*.deb rpm/*.rpm; do package "$f"; done
# An index names the files above it, so it is put after them; the signed file of each repository
# is last.
for f in mica.asc mica.gpg mica.repo mica.sources deb/Packages deb/Packages.gz deb/Release deb/Release.gpg; do put "$f" "$short"; done
put deb/InRelease "$short"
find rpm/repodata -type f ! -name 'repomd.xml*' | sort >"$work/repodata"
while read -r f; do put "$f" 'public, max-age=31536000, immutable'; done <"$work/repodata"
put rpm/repodata/repomd.xml "$short"
put rpm/repodata/repomd.xml.asc "$short"
