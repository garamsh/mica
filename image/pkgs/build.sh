#!/bin/bash
# Builds the guest kernel of image/pkgs/docker-bake.hcl in the pinned BuildKit of
# image/builder/builder.env and writes <out-dir>/kernel-guest-naru/{vmlinux,kernel.config}. It runs on
# the host, because BuildKit needs the Docker daemon, which the builder container cannot reach. It
# fails unless the stage-0 builder the kernel starts from has the config digest of builder.env, the
# same one image/builder/run.sh checks.
# NARU_PKGS_BUILDER names the buildx builder to build in; unset, a builder of the pinned
# BUILDKIT_IMAGE is created under a name derived from that image and reused.
#
# Usage: build.sh <out-dir>
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <out-dir>" >&2
  exit 2
fi
here=$(cd "$(dirname "$0")" && pwd)
mkdir -p "$1"
out=$(cd "$1" && pwd)
# shellcheck source=../builder/builder.env
. "$here/../builder/builder.env"
# shellcheck source=../build.env
. "$here/../build.env"

docker=${DOCKER:-docker}
if ! "$docker" version >/dev/null 2>&1; then
  echo "pkgs: no container engine is reachable by this user: $docker version fails" >&2
  exit 1
fi
# The BuildKit container run.sh creates; see there for why it is not the daemon's own BuildKit.
bk=${NARU_PKGS_BUILDER:-$("$here/../builder/buildkit-name.sh" "$BUILDKIT_IMAGE")}
if ! "$docker" buildx inspect "$bk" >/dev/null 2>&1; then
  if [ -n "${NARU_PKGS_BUILDER:-}" ]; then
    echo "builder $NARU_PKGS_BUILDER does not exist" >&2
    exit 1
  fi
  "$docker" buildx create --name "$bk" --driver docker-container --driver-opt "image=$BUILDKIT_IMAGE" >&2
fi

rm -rf "$out/kernel-guest-naru" "$out/builder.tar" "$out/metadata.json"
export OUT=$out
cd "$here"
"$docker" buildx bake --builder "$bk" --file docker-bake.hcl --provenance=false --sbom=false \
  --allow "fs.read=$here/../builder" --allow "fs.write=$out" --metadata-file "$out/metadata.json" >&2

got=$(awk '/^  "builder": \{/ { in_b = 1 } in_b && /"containerimage.config.digest"/ { gsub(/[",]/, "", $2); print $2; exit }' "$out/metadata.json")
if [ "$got" != "$BUILDER_CONFIG_DIGEST" ]; then
  rm -rf "$out/kernel-guest-naru"
  echo "pkgs: the builder the kernel starts from has config digest ${got:-none}, not the $BUILDER_CONFIG_DIGEST of builder.env" >&2
  exit 1
fi
rm -f "$out/builder.tar" "$out/metadata.json"
echo "pkgs: built $out/kernel-guest-naru" >&2
