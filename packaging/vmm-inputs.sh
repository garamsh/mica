#!/bin/bash
# Lays out under <inputs>/vmm the VMMs packaging/build.sh reads there, from the two directories
# tooling/firecracker/fetch.sh and tooling/cloud-hypervisor/fetch.sh wrote: each VMM's binary, its
# licence notices, its version and the earlier versions it restores a saved VM with (ADR 0234).
#
# Usage: vmm-inputs.sh <firecracker fetch dir> <cloud-hypervisor fetch dir> <inputs>
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <firecracker fetch dir> <cloud-hypervisor fetch dir> <inputs>" >&2
  exit 2
fi
firecracker=$1
cloud_hypervisor=$2
inputs=$3

# lay <fetch dir> <directory under vmm> <binary's name> <binary's path> <version>
lay() {
  local from=$1 to=$inputs/vmm/$2 bin=$3 path=$4 version=$5 d v
  mkdir -p "$to"
  cp "$path" "$from/$bin-notices"/* "$to/"
  echo "$version" >"$to/version"
  for d in "$from/restores"/*/; do
    [ -d "$d" ] || continue
    v=$(basename "$d")
    mkdir -p "$to/restores/$v"
    cp "$d$bin" "$to/restores/$v/"
  done
}

# shellcheck disable=SC1091
. "$firecracker/inputs.env"
# shellcheck disable=SC1091
. "$cloud_hypervisor/inputs.env"
lay "$firecracker" firecracker firecracker "$MICA_FIRECRACKER" "$MICA_FIRECRACKER_VERSION"
lay "$cloud_hypervisor" cloud_hypervisor cloud-hypervisor "$MICA_CLOUD_HYPERVISOR" "$MICA_CLOUD_HYPERVISOR_VERSION"
