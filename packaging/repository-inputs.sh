#!/usr/bin/env bash
# repository-inputs.sh gathers the packages of the signed apt and dnf repositories (ADR 0116).
#
#   repository-inputs.sh <store address> <dest> [<kept dir>]
#
# <store address> is where releases are read, <public address>/<prefix> (ADR 0095): it serves
# index.json and, for each release, <version>/SHA256SUMS, its cosign bundle
# SHA256SUMS.sigstore.json and the files it lists. Each release of the index that is not a
# pre-release has its SHA256SUMS verified as signed by $RELEASE_IDENTITY@refs/tags/<version>, the
# release workflow at that tag, and its .deb and .rpm files put into <dest>, each checked against
# the SHA-256 the index lists and against the line of that SHA256SUMS. A file <kept dir> holds with
# that SHA-256, as an earlier run left it, is moved from there and not downloaded; one with another
# is not used (ADR 0238). The log says of each file which it was.
# A file name that two releases share is refused: the repositories hold every release side by side.
# The output is what packaging/repository.sh takes as <packages>.
set -euo pipefail

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  echo "usage: repository-inputs.sh <store address> <dest> [<kept dir>]" >&2
  exit 2
fi
store=${1%/}
dest=$2
kept=${3:-}
: "${RELEASE_IDENTITY:?repository-inputs: RELEASE_IDENTITY is not set}"
for tool in jq cosign; do
  command -v "$tool" >/dev/null || { echo "repository-inputs: $tool is not installed" >&2; exit 1; }
done

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$dest"

curl -fsS --retry 3 -o "$work/index.json" "$store/index.json"
jq -e '.releases | type == "array"' "$work/index.json" >/dev/null \
  || { echo "repository-inputs: $store/index.json is not an index: it has no releases array" >&2; exit 1; }

n=0
taken=0
while read -r version; do
  for f in SHA256SUMS SHA256SUMS.sigstore.json; do
    curl -fsS --retry 3 -o "$work/$f" "$store/$version/$f"
  done
  if ! cosign verify-blob --bundle "$work/SHA256SUMS.sigstore.json" \
    --certificate-identity "$RELEASE_IDENTITY@refs/tags/$version" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com "$work/SHA256SUMS" >/dev/null; then
    echo "repository-inputs: $version/SHA256SUMS is not signed by the release of $version" >&2
    exit 1
  fi
  while read -r name sum; do
    if [ -e "$dest/$name" ]; then
      echo "repository-inputs: $name is in more than one release; the repositories cannot hold both" >&2
      exit 1
    fi
    have=
    if [ -n "$kept" ] && [ -f "$kept/$name" ]; then
      have=$(sha256sum "$kept/$name" | cut -d' ' -f1)
      if [ "$have" != "$sum" ]; then
        echo "repository-inputs: the kept $name is $have, not $sum of $version: it is not used" >&2
      fi
    fi
    if [ "$have" = "$sum" ]; then
      mv "$kept/$name" "$dest/$name"
      taken=$((taken + 1))
      echo "repository-inputs: kept $version/$name" >&2
    else
      curl -fsS --retry 3 -o "$dest/$name" "$store/$version/$name"
      echo "repository-inputs: downloaded $version/$name" >&2
      have=$(sha256sum "$dest/$name" | cut -d' ' -f1)
      if [ "$have" != "$sum" ]; then
        echo "repository-inputs: $version/$name is $have, and the index lists $sum" >&2
        exit 1
      fi
    fi
    if ! grep -Fxq "$sum  $name" "$work/SHA256SUMS" && ! grep -Fxq "$sum *$name" "$work/SHA256SUMS"; then
      echo "repository-inputs: $version/SHA256SUMS does not list $name with $sum" >&2
      exit 1
    fi
    n=$((n + 1))
  done < <(jq -r --arg v "$version" '.releases[] | select(.version == $v) | .files[] | select(.name | test("\\.(deb|rpm)$")) | "\(.name) \(.sha256)"' "$work/index.json")
  echo "repository-inputs: $version read and checked" >&2
done < <(jq -r '.releases[] | select(.prerelease | not) | .version' "$work/index.json")

if [ "$n" -eq 0 ]; then
  echo "repository-inputs: the index at $store lists no .deb or .rpm file of a release that is not a pre-release" >&2
  exit 1
fi
echo "repository-inputs: $n package file(s) in $dest: $((n - taken)) downloaded, $taken kept from an earlier run" >&2
