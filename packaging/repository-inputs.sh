#!/usr/bin/env bash
# repository-inputs.sh gathers the packages of the signed apt and dnf repositories (ADR 0116).
#
#   repository-inputs.sh <store address> <dest>
#
# <store address> is where releases are read, <public address>/<prefix> (ADR 0095): it serves
# index.json and, for each release, <version>/SHA256SUMS and the files it lists. Each release of
# the index that is not a pre-release has its .deb and .rpm files fetched into <dest>, and each is
# checked against the SHA-256 the index lists and against the line of that release's SHA256SUMS.
# A file name that two releases share is refused: the repositories hold every release side by side.
# The output is what packaging/repository.sh takes as <packages>.
set -euo pipefail

if [ "$#" -ne 2 ]; then
  echo "usage: repository-inputs.sh <store address> <dest>" >&2
  exit 2
fi
store=${1%/}
dest=$2
command -v jq >/dev/null || { echo "repository-inputs: jq is not installed" >&2; exit 1; }

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$dest"

curl -fsS --retry 3 -o "$work/index.json" "$store/index.json"
jq -e '.releases | type == "array"' "$work/index.json" >/dev/null \
  || { echo "repository-inputs: $store/index.json is not an index: it has no releases array" >&2; exit 1; }

n=0
while read -r version; do
  curl -fsS --retry 3 -o "$work/SHA256SUMS" "$store/$version/SHA256SUMS"
  while read -r name sum; do
    if [ -e "$dest/$name" ]; then
      echo "repository-inputs: $name is in more than one release; the repositories cannot hold both" >&2
      exit 1
    fi
    curl -fsS --retry 3 -o "$dest/$name" "$store/$version/$name"
    have=$(sha256sum "$dest/$name" | cut -d' ' -f1)
    if [ "$have" != "$sum" ]; then
      echo "repository-inputs: $version/$name is $have, and the index lists $sum" >&2
      exit 1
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
echo "repository-inputs: $n package file(s) in $dest" >&2
