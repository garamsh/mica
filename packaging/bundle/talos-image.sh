#!/usr/bin/env bash
# talos-image.sh pushes the Talos system extension of a release to the registry and adds it to the
# list of images the release index carries (ADR 0190):
#
#   talos-image.sh <version> <release dir> <bundle.json> <repository prefix>
#
# <release dir> holds the release's mvmd-shim-talos-extension-<version>-linux-amd64.oci.tar, an OCI
# image layout; skopeo copies it as it is, with the manifest's digest, to
# <prefix>/mvmd-shim:<version>, unless that tag exists already, which is a release published
# once: its digest is read and nothing is pushed. <bundle.json> is the {"images": [...]} the
# workflow's images job built, and gains {"name": "mvmd-shim-talos-extension", "reference", "digest"}.
# The tar stays a release asset. skopeo and docker use the credentials docker login stored.
set -euo pipefail

if [ "$#" -ne 4 ]; then
  echo "usage: $0 <version> <release dir> <bundle.json> <repository prefix>" >&2
  exit 2
fi
version=$1
dir=$2
bundle=$3
prefix=$4

command -v jq >/dev/null || { echo "talos-image: jq is not installed" >&2; exit 1; }
command -v skopeo >/dev/null || { echo "talos-image: skopeo is not installed" >&2; exit 1; }
tar=$dir/mvmd-shim-talos-extension-$version-linux-amd64.oci.tar
[ -f "$tar" ] || { echo "talos-image: $tar is missing" >&2; exit 1; }
jq -e '.images | type == "array"' "$bundle" >/dev/null || { echo "talos-image: $bundle is not a list of images" >&2; exit 1; }

ref=$prefix/talos/mvmd-shim:$version
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
if docker buildx imagetools inspect "$ref" --format '{{json .Manifest.Digest}}' >"$work/digest.json" 2>/dev/null; then
  digest=$(jq -r . "$work/digest.json")
  echo "talos-image: $ref is published already, at $digest"
else
  skopeo copy --digestfile "$work/digest" "oci-archive:$tar" "docker://$ref" >&2
  digest=$(cat "$work/digest")
  echo "talos-image: pushed $ref at $digest"
fi
case "$digest" in
  sha256:????????????????????????????????????????????????????????????????) ;;
  *) echo "talos-image: the extension has no digest: $digest" >&2; exit 1 ;;
esac
jq --arg ref "$ref" --arg digest "$digest" \
  '.images += [{name: "mvmd-shim-talos-extension", reference: $ref, digest: $digest}]' "$bundle" >"$work/bundle.json"
mv "$work/bundle.json" "$bundle"
