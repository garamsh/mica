#!/bin/bash
# Builds the Talos system extension of MICA's containerd shim (ADR 0118, ADR 0154 item 5) as an OCI
# image in an OCI image layout tar, <out>/mica-shim-talos-extension-<version>-linux-<arch>.oci.tar,
# whose index names the image <version>. The image holds what Talos reads from an extension:
# manifest.yaml, from manifest.yaml.tmpl with the version, and rootfs/, which is rootfs/ here with
# the shim binary at usr/local/bin/containerd-shim-mica-v2. Every entry is dated
# SOURCE_DATE_EPOCH of image/build.env, so the same inputs give the same image. A release publishes
# the file and an operator puts the image in a node's schematic (ADR 0120); this script pushes
# nothing.
#
# Usage: build.sh <version> <arch> <shim binary> <out>
set -euo pipefail

if [ "$#" -ne 4 ]; then
  echo "usage: $0 <version> <arch> <shim binary> <out>" >&2
  exit 2
fi
version=$1
arch=$2
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
shim=$(cd "$(dirname "$3")" && pwd)/$(basename "$3")
mkdir -p "$4"
out=$(cd "$4" && pwd)

if ! printf '%s' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$'; then
  echo "talos extension: the version $version is not v and a semantic version" >&2
  exit 1
fi
if [ ! -f "$shim" ]; then
  echo "talos extension: the shim binary $shim is missing" >&2
  exit 1
fi

# shellcheck source=../../image/build.env
. "$root/image/build.env"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/ext"
sed "s/@VERSION@/$version/" "$here/manifest.yaml.tmpl" >"$work/ext/manifest.yaml"
cp -R "$here/rootfs" "$work/ext/rootfs"
mkdir -p "$work/ext/rootfs/usr/local/bin"
install -m 0755 "$shim" "$work/ext/rootfs/usr/local/bin/containerd-shim-mica-v2"
# The modes the image carries do not depend on the checkout's umask.
find "$work/ext" -type d -exec chmod 0755 {} +
find "$work/ext" -type f ! -path '*/usr/local/bin/*' -exec chmod 0644 {} +

image="$out/mica-shim-talos-extension-$version-linux-$arch.oci.tar"
(cd "$root/tooling/packages" && SOURCE_DATE_EPOCH="$SOURCE_DATE_EPOCH" go run ./cmd/mica-ociimage "$work/ext" "$version" "$arch" "$image")
