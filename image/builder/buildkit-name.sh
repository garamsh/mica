#!/bin/bash
# Prints the name of the buildx builder for a BuildKit image reference: naru-buildkit- and the first 16
# hex digits of the reference's SHA-256. The name has a fixed length that a builder name accepts, and
# two references that differ anywhere get different names, so no cut of the reference can make two
# collide. image/builder/run.sh and image/pkgs/build.sh share the builder by calling this.
#
# Usage: buildkit-name.sh <image-reference>
set -euo pipefail

if [ "$#" -ne 1 ] || [ -z "$1" ]; then
  echo "usage: $0 <image-reference>" >&2
  exit 2
fi
sum=$(printf '%s' "$1" | sha256sum)
echo "naru-buildkit-${sum:0:16}"
