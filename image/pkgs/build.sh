#!/bin/bash
# Builds every package of image/pkgs/docker-bake.hcl in the pinned BuildKit of image/builder/builder.env
# and writes each as an OCI tar, <out-dir>/<name>.tar (docs/architecture/naru/image.md §The package graph,
# naru ADR 0075). It runs on the host, because BuildKit needs the Docker daemon, which the builder
# container cannot reach. It fails unless the stage-0 builder the packages start from has the config
# digest of builder.env, the same one image/builder/run.sh checks. NARU_PKGS_NO_CACHE=1 builds
# every stage anew, which make image-repro sets so that its two builds share nothing.
# MVMD_COMMIT is the mvmd commit the image carries; unset, it is this repository's HEAD.
# NARU_PKGS_BUILDER names the buildx builder to build in; unset, a builder of the pinned BUILDKIT_IMAGE is created under a name derived from that image and reused.
#
# Usage: build.sh <out-dir> [<group>...]
# The groups are those of the bake file: default (what make image needs), upgrade (the two
# variants the upgrade tests put on a running Node, naru ADR 0025) and guest-kernel (the guest kernel
# the mvm-guest package carries, ADR 0080). Without a group, default.
set -euo pipefail

if [ "$#" -lt 1 ]; then
  echo "usage: $0 <out-dir> [<group>...]" >&2
  exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1"
out=$(cd "$1" && pwd)
shift
groups=("${@:-default}")
# shellcheck source=../builder/builder.env
. "$here/../builder/builder.env"
# shellcheck source=../build.env
. "$here/../build.env"

# The version the image is built for (the Makefile's IMAGE_VERSION): naru-init reports it and the
# naru-orch extension names it.
: "${NARU_VERSION:?pkgs: NARU_VERSION is the version the image is built for}"
# The mvmd commit the image carries is this repository's HEAD; a dirty tree does not fail it, for
# the image labels name the commit built, not the exact tree state. The mvmd module is pinned with a
# replace directive in the merged repository, so naru-release cannot resolve it as a version.
MVMD_COMMIT=${MVMD_COMMIT:-$(git -C "$here/../.." rev-parse HEAD)}
export MVMD_COMMIT
docker=${DOCKER:-docker}
if ! "$docker" version >/dev/null 2>&1; then
  echo "pkgs: no container engine is reachable by this user: $docker version fails" >&2
  exit 1
fi
# The BuildKit container run.sh creates; see there for why it is not the daemon's own BuildKit.
# NARU_PKGS_BUILDER names an existing builder to build in; unset, the builder of the pinned
# BUILDKIT_IMAGE is created under a name derived from a digest of that image reference when absent.
bk=${NARU_PKGS_BUILDER:-$("$here/../builder/buildkit-name.sh" "$BUILDKIT_IMAGE")}
if ! "$docker" buildx inspect "$bk" >/dev/null 2>&1; then
  if [ -n "${NARU_PKGS_BUILDER:-}" ]; then
    echo "builder $NARU_PKGS_BUILDER does not exist" >&2
    exit 1
  fi
  "$docker" buildx create --name "$bk" --driver docker-container --driver-opt "image=$BUILDKIT_IMAGE" >&2
fi

rm -f "$out"/*.tar "$out/metadata.json"
export OUT=$out
# The throwaway root a test image trusts (NARU_TEST_ROOT, the PEM file make test-qemu makes, naru ADR 0026),
# in a directory of its own for the initramfs packages to copy: the context holds nothing else, and
# nothing at all for a release.
rm -rf "$out/testroot"
mkdir -p "$out/testroot"
if [ -n "${NARU_TEST_ROOT:-}" ]; then
  cp "$NARU_TEST_ROOT" "$out/testroot/ca.pem"
fi
export TESTROOT=$out/testroot
cd "$here"
"$docker" buildx bake --builder "$bk" --file docker-bake.hcl --provenance=false --sbom=false \
  --allow fs.read=../.. --allow "fs.read=$out/testroot" --allow "fs.write=$out" \
  ${NARU_PKGS_NO_CACHE:+--no-cache} --metadata-file "$out/metadata.json" "${groups[@]}" >&2

got=$(awk '/^  "builder": \{/ { in_b = 1 } in_b && /"containerimage.config.digest"/ { gsub(/[",]/, "", $2); print $2; exit }' "$out/metadata.json")
if [ "$got" != "$BUILDER_CONFIG_DIGEST" ]; then
  echo "pkgs: the builder the packages start from has config digest ${got:-none}, not the $BUILDER_CONFIG_DIGEST of builder.env" >&2
  exit 1
fi
rm -f "$out/builder.tar" "$out/metadata.json"
set -- "$out"/*.tar
echo "pkgs: built $# package(s) into $out" >&2
