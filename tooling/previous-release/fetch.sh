#!/bin/bash
# Fetches the release before the tree's, which the upgrade tests start from (make
# test-kubernetes-upgrade): its packages, its chart and the images of its chart, from where an
# operator takes them (docs/operations/cluster-install.md §The release's bundle). RELEASE_VERSION is
# the one place that names it. The files are verified by the SHA-256 the release's SHA256SUMS
# lists, the images by the digest the release's entry in the index lists.
#
# Moved by: the lead, to the last patch release of a minor once the next minor is what dev becomes.
# No bot proposes it.
#
# Usage: fetch.sh <output-dir>
#        fetch.sh version | next
# <output-dir>/<RELEASE_VERSION>/ receives the .deb files, the chart and <image>-<version>.oci.tar,
# the names make packages, make bundle and packaging/bundle/images.sh give the tree's. Files already
# there that match their pins are not fetched again. "version" prints RELEASE_VERSION, and "next"
# the first release of the minor after it, which the tests build the tree as.
set -euo pipefail

RELEASE_VERSION=v0.4.2
RELEASE_SHIM_SHA256=352db7338353a9b235c98b044bfb69ec42eb302db549a8483ae300e88547f3d5
RELEASE_CHART_SHA256=1020762e132e56c4a9d2f4e590cbcc5dfe2450106ac44fc8ea25866ec39ff6b8
RELEASE_NODE_DIGEST=sha256:e24952b616dbb0eaa23eb40be4b538a74c3ff808624ddf1df98cb977c035b248
RELEASE_CONTROLLER_DIGEST=sha256:55001e84ff3947106a9e7f5881ea661a9ca96cbf66b6a254675b125ab700637a

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <output-dir> | version | next" >&2
  exit 2
fi
case "$1" in
  version) echo "$RELEASE_VERSION"; exit ;;
  next)
    IFS=. read -r major minor _ <<<"$RELEASE_VERSION"
    echo "$major.$((minor + 1)).0"
    exit
    ;;
esac
if [ "$(uname -m)" != x86_64 ]; then
  echo "fetch.sh: MICA's packages are amd64 only, not $(uname -m)" >&2
  exit 1
fi
command -v skopeo >/dev/null || { echo "fetch.sh: skopeo is not installed" >&2; exit 1; }
mkdir -p "$1/$RELEASE_VERSION"
out=$(cd "$1/$RELEASE_VERSION" && pwd)
# What is fetched is made here and moved to its name once it is checked.
work=$(mktemp -d "$out/.fetch.XXXXXX")
trap 'rm -rf "$work"' EXIT

# download <file> <sha256>, retried as tooling/firecracker/fetch.sh retries.
download() {
  local url="https://dl.garam.sh/mica/$RELEASE_VERSION/$1" got
  if [ -f "$out/$1" ] && [ "$(sha256sum "$out/$1" | cut -d' ' -f1)" = "$2" ]; then return; fi
  curl --fail --silent --show-error --location --connect-timeout 30 --retry 7 --retry-all-errors \
    --output "$work/$1" "$url" || { echo "fetch.sh: downloading $url failed" >&2; exit 1; }
  got=$(sha256sum "$work/$1" | cut -d' ' -f1)
  if [ "$got" != "$2" ]; then
    echo "fetch.sh: $url has SHA-256 $got, not the pinned $2" >&2
    exit 1
  fi
  mv "$work/$1" "$out/$1"
}

# image <name> <digest>. The manifest's digest names every blob's, which the node checks when it
# imports the archive.
image() {
  local file="$1-$RELEASE_VERSION.oci.tar" from="docker://registry.garam.sh/mica/$1@$2"
  if [ -f "$out/$file" ] && [ "$(skopeo inspect --format '{{.Digest}}' "oci-archive:$out/$file")" = "$2" ]; then return; fi
  skopeo copy --quiet --retry-times 7 --preserve-digests "$from" "oci-archive:$work/$file" ||
    { echo "fetch.sh: copying $from failed" >&2; exit 1; }
  mv "$work/$file" "$out/$file"
}

download "mica-node_${RELEASE_VERSION#v}_amd64.deb" "$RELEASE_SHIM_SHA256"
download "mica-chart-$RELEASE_VERSION.tgz" "$RELEASE_CHART_SHA256"
image mica-node "$RELEASE_NODE_DIGEST"
image mica-controller "$RELEASE_CONTROLLER_DIGEST"
echo "fetch.sh: MICA $RELEASE_VERSION's package mica-node, chart and images, from their pins"
