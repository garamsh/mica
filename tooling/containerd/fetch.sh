#!/bin/bash
# Fetches the pinned containerd and crictl the e2e test of the containerd path runs: containerd with
# its CRI plugin runs containerd-shim-mvmd-v2 for a Pod of an mvmd handler, and crictl drives that
# containerd as the kubelet does. Each tarball is verified by SHA-256 before it is unpacked. The
# digests are the ones each release publishes beside the asset (containerd's .sha256sum, crictl's
# .sha256), checked against the files as downloaded.
#
# containerd is 2.2.6, the release whose CRI plugin ADR 0192 read, so the shim and the node agent
# get the OCI spec that release writes. GHSA-vwhp-8p66-mq4f, GHSA-rp3h-jf77-q9p4,
# GHSA-p7v4-vr35-mj6f, GHSA-pg57-6jwg-q645 and GHSA-7jxh-36q5-gcqv affect it; each needs a hostile
# image, registry or CRI caller, and the test pulls only the images it serves itself and is its
# only caller.
#
# Moved by: the PM, with tooling/firecracker/fetch.sh's monthly review, and when the containerd the
# clusters run moves. No bot proposes it.
#
# Usage: fetch.sh <output-dir>
# <output-dir> keeps the downloads in dl/ and receives containerd, crictl and inputs.env, which
# names both. Files already there that match their pins are not fetched again.
set -euo pipefail

CONTAINERD_VERSION=2.2.6
CONTAINERD_URL_BASE=https://github.com/containerd/containerd/releases/download/v$CONTAINERD_VERSION
CONTAINERD_TGZ_SHA256_amd64=d298fe9af57d2624556baf497a1fee85b1e21f88f525775646e2ed4d295831ef
CONTAINERD_TGZ_SHA256_arm64=c5b28ff9a75f5cba5aaa0ca0191cf0ae78b91f184627ffc6b20f52240cf5fb09
CRICTL_VERSION=v1.38.0
CRICTL_URL_BASE=https://github.com/kubernetes-sigs/cri-tools/releases/download/$CRICTL_VERSION
CRICTL_TGZ_SHA256_amd64=0c88573bc61e6af0093ccd65297532d22955456a4cdd953454e32eb0c6be40a9
CRICTL_TGZ_SHA256_arm64=7466d61c9963da916b51a737e359eec68fc5f02a496bda9114cf39a2ab7b2a30

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <output-dir>" >&2
  exit 2
fi
mkdir -p "$1"
out=$(cd "$1" && pwd)

case "$(uname -m)" in
  x86_64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *)
    echo "fetch.sh: no pins for $(uname -m)" >&2
    exit 1
    ;;
esac
pin() { local name=$1_$arch; echo "${!name}"; }

digest_is() { [ -f "$1" ] && [ "$(sha256sum "$1" | cut -d' ' -f1)" = "$2" ]; }

# download <url> <sha256> puts the file the digest names at $downloaded, kept in <output-dir>/dl,
# retried as tooling/firecracker/fetch.sh retries; the digest is checked on every use.
download() {
  local file="$out/dl/${1##*/}"
  mkdir -p "$out/dl"
  if ! digest_is "$file" "$2"; then
    rm -f "$file" "$file.part"
    curl --fail --silent --show-error --location --connect-timeout 30 --retry 4 --retry-all-errors \
      --output "$file.part" "$1" || { echo "fetch.sh: downloading $1 failed" >&2; exit 1; }
    local got
    got=$(sha256sum "$file.part" | cut -d' ' -f1)
    if [ "$got" != "$2" ]; then
      echo "fetch.sh: $1 has SHA-256 $got, not the pinned $2" >&2
      exit 1
    fi
    mv "$file.part" "$file"
  fi
  downloaded=$file
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

download "$CONTAINERD_URL_BASE/containerd-static-$CONTAINERD_VERSION-linux-$arch.tar.gz" "$(pin CONTAINERD_TGZ_SHA256)"
tar -xzf "$downloaded" -C "$work" bin/containerd
install -m 0755 "$work/bin/containerd" "$out/containerd"
download "$CRICTL_URL_BASE/crictl-$CRICTL_VERSION-linux-$arch.tar.gz" "$(pin CRICTL_TGZ_SHA256)"
tar -xzf "$downloaded" -C "$work" crictl
install -m 0755 "$work/crictl" "$out/crictl"
echo "fetch.sh: containerd $CONTAINERD_VERSION and crictl $CRICTL_VERSION, from their pinned tarballs"

{
  echo "MVMD_E2E_CONTAINERD=$out/containerd"
  echo "MVMD_E2E_CRICTL=$out/crictl"
} >"$out/inputs.env"
