#!/usr/bin/env bash
# images.sh builds the container images of the install bundle's chart (ADR 0120 item 4, ADR 0178),
# mica-node and mica-controller, at a release's version, and writes <out>/images.json, the list the
# release index carries:
#
#   {"images": [{"name": "mica-node", "reference": "<repository>/mica-node:v0.1.0", "digest": "sha256:..."}, ...]}
#
#   images.sh <version> <packages dir> <out> [<repository prefix>]
#
# <packages dir> holds the .deb files `make packages` built; the programs are built here, as release
# builds. With no repository prefix each image is written as an OCI image layout tar,
# <out>/<name>-<version>.oci.tar, and nothing is pushed. With one, such as registry.example/mica,
# an image is pushed as <prefix>/<name>:<version>, unless that tag exists already, which is a
# release published once: its digest is read and nothing is pushed or built. Every image is built
# with SOURCE_DATE_EPOCH, the commit's time, so a build of one commit gives one digest. The builder
# is the one BUILDX_BUILDER names, which must be a docker-container builder (rewrite-timestamp).
# IMAGE_TAG, in the environment, is the tag a pushed or written image takes in place of <version>,
# which still stamps the programs; the snapshot workflow names its images by commit with it.
set -euo pipefail

if [ "$#" -lt 3 ] || [ "$#" -gt 4 ]; then
  echo "usage: $0 <version> <packages dir> <out> [<repository prefix>]" >&2
  exit 2
fi
version=$1
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
packages=$(cd "$2" && pwd)
mkdir -p "$3"
out=$(cd "$3" && pwd)
prefix=${4:-}

if ! printf '%s' "$version" | grep -Eq '^v[0-9A-Za-z][0-9A-Za-z.+-]*$'; then
  echo "images: the version $version is not a tag name starting with v" >&2
  exit 1
fi
command -v jq >/dev/null || { echo "images: jq is not installed" >&2; exit 1; }
epoch=$(git -C "$root" log -1 --format=%ct)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# build_program <module> <output> <program>: one of the images' programs, built as a release build,
# stamped with the release it is of, which the node agent and mica-controller check their release
# window by (ADR 0188).
build_program() {
  (cd "$root/$1" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false \
    -ldflags="-s -w -X github.com/garamsh/mica/lib/release.version=$version" -o "$2" "./cmd/$3")
}
mkdir -p "$work/node/debs" "$work/controller"
build_program host "$work/node/mica-node" mica-node
build_program host "$work/node/mica-device-reader" mica-device-reader
build_program controller "$work/controller/mica-controller" mica-controller
for p in micad mica mica-guest mica-vmm-firecracker mica-vmm-cloud-hypervisor; do
  set -- "$packages/${p}_"*.deb
  if [ "$#" -ne 1 ] || [ ! -f "$1" ]; then
    echo "images: $packages holds no single ${p}_*.deb" >&2
    exit 1
  fi
  cp "$1" "$work/node/debs/"
done
# Every file is dated at the commit, as the image's layers are.
find "$work" -exec touch -h -d "@$epoch" {} +

tag=${IMAGE_TAG:-$version}
if [ -n "${IMAGE_TAG:-}" ] && ! printf '%s' "$tag" | grep -Eq '^[0-9A-Za-z][0-9A-Za-z._-]{0,127}$'; then
  echo "images: the tag $tag is not an image tag" >&2
  exit 1
fi

ref() { printf '%s/%s:%s' "$prefix" "$1" "$tag"; }

entries=()
for name in mica-node mica-controller; do
  case "$name" in
    mica-node) ctx=$work/node dockerfile=$here/node.Dockerfile ;;
    mica-controller) ctx=$work/controller dockerfile=$here/controller.Dockerfile ;;
  esac
  meta=$work/$name.meta.json
  if [ -n "$prefix" ]; then
    if docker buildx imagetools inspect "$(ref "$name")" --format '{{json .Manifest.Digest}}' >"$work/$name.digest" 2>/dev/null; then
      digest=$(jq -r . "$work/$name.digest")
      echo "images: $(ref "$name") is published already, at $digest"
    else
      SOURCE_DATE_EPOCH=$epoch docker buildx build --provenance=false --sbom=false \
        --file "$dockerfile" --tag "$(ref "$name")" \
        --output "type=image,push=true,rewrite-timestamp=true" --metadata-file "$meta" "$ctx" >&2
      digest=$(jq -r '."containerimage.digest"' "$meta")
      echo "images: pushed $(ref "$name") at $digest"
    fi
    reference=$(ref "$name")
  else
    SOURCE_DATE_EPOCH=$epoch docker buildx build --provenance=false --sbom=false \
      --file "$dockerfile" \
      --output "type=oci,dest=$out/$name-$tag.oci.tar,rewrite-timestamp=true" --metadata-file "$meta" "$ctx" >&2
    digest=$(jq -r '."containerimage.digest"' "$meta")
    reference=$name:$tag
    echo "images: built $out/$name-$tag.oci.tar at $digest"
  fi
  case "$digest" in
    sha256:????????????????????????????????????????????????????????????????) ;;
    *) echo "images: $name has no digest: $digest" >&2; exit 1 ;;
  esac
  entries+=("$(jq -n --arg name "$name" --arg reference "$reference" --arg digest "$digest" '{name: $name, reference: $reference, digest: $digest}')")
done
printf '%s\n' "${entries[@]}" | jq -s '{images: .}' >"$out/images.json"
echo "images: wrote $out/images.json, $(jq '.images | length' "$out/images.json") image(s)"
