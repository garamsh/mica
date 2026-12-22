#!/usr/bin/env bash
# release-index.sh prints the release index with the release of a version added.
#
#   release-index.sh <index> <version> <commit> <release dir> [<images file>]
#
# <index> is the index as published (mica/index.json), or a file that does not exist, which is an
# index with no release. <release dir> holds the release's assets and the SHA256SUMS that lists them
# (ADR 0095). The index is {"releases": [...]}, newest first, and each release is
#
#   {"version": "v0.1.0", "prerelease": false, "commit": "<sha>",
#    "files": [{"name": "...", "size": 123, "sha256": "..."}, ...]}
#
# where files are the assets SHA256SUMS lists, in its order, the package files' signatures and the
# public key mica.asc among them when the release is signed (ADR 0106); SHA256SUMS and its
# signatures SHA256SUMS.asc and SHA256SUMS.sigstore.json are published beside them and are not
# listed. With an <images file>, the images.json that packaging/bundle/images.sh wrote, the entry
# also carries "images": [{"name", "reference", "digest"}, ...], the container images of the
# install bundle (ADR 0178). A version already in the index
# is kept as it is when the new entry is the same, and refused when it differs: a release is
# published once and never changed. A version with a "-" in it is a pre-release.
set -euo pipefail

if [ "$#" -lt 4 ] || [ "$#" -gt 5 ]; then
  echo "usage: release-index.sh <index> <version> <commit> <release dir> [<images file>]" >&2
  exit 2
fi
index=$1
version=$2
commit=$3
dir=$4
images_file=${5:-}

command -v jq >/dev/null || { echo "release-index: jq is not installed" >&2; exit 1; }
[ -s "$dir/SHA256SUMS" ] || { echo "release-index: $dir/SHA256SUMS is missing or empty" >&2; exit 1; }

case "$version" in
  *-*) prerelease=true ;;
  *) prerelease=false ;;
esac

if [ -e "$index" ]; then
  jq -e '.releases | type == "array"' "$index" >/dev/null \
    || { echo "release-index: $index is not an index: it has no releases array" >&2; exit 1; }
  old=$(cat "$index")
else
  old='{"releases":[]}'
fi

# SHA256SUMS lines are "<sha256>  <name>"; the size is the file's own, which the caller has checked
# against the sum.
files=$(
  while read -r sum name; do
    name=${name#\*}
    size=$(stat -c %s "$dir/$name")
    jq -n --arg name "$name" --argjson size "$size" --arg sha256 "$sum" '{name: $name, size: $size, sha256: $sha256}'
  done <"$dir/SHA256SUMS" | jq -s .
)

images=null
if [ -n "$images_file" ]; then
  images=$(jq -ce '.images | if type == "array" and length > 0 and all(.[]; has("name") and has("reference") and has("digest")) then . else error("no images") end' "$images_file") \
    || { echo "release-index: $images_file is not a list of images" >&2; exit 1; }
fi

entry=$(jq -n --arg version "$version" --argjson prerelease "$prerelease" --arg commit "$commit" --argjson files "$files" --argjson images "$images" \
  '{version: $version, prerelease: $prerelease, commit: $commit, files: $files} + (if $images == null then {} else {images: $images} end)')

jq --argjson entry "$entry" '
  (.releases | map(select(.version == $entry.version))) as $same
  | if ($same | length) == 0 then .releases = [$entry] + .releases
    elif $same[0] == $entry then .
    else error("release-index: \($entry.version) is in the index and differs from this build") end
' <<<"$old"
