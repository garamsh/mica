#!/bin/bash
# Fetches the pinned k3s that make test-kubernetes installs as the one real Kubernetes node: the k3s
# binary, the images of its own Pods, and the install script that writes its systemd unit. The binary
# and the images are verified by the SHA-256 the release publishes in sha256sum-amd64.txt, the
# script by the SHA-256 it has at the release's commit.
#
# k3s is of Kubernetes 1.36, the minor version make test-controller's API server has, and its
# containerd is 2.3. The GitHub Advisory Database lists no advisory for the version.
#
# Moved by: the PM, with tooling/firecracker/fetch.sh's monthly review, and when make
# test-controller's Kubernetes moves. No bot proposes it. To look at then: the volume attributes a
# kubelet adds for podInfoOnMount, which host/internal/node/door/volume.go lists.
#
# Usage: fetch.sh <output-dir>
# <output-dir> receives k3s, k3s-airgap-images-amd64.tar.zst and install.sh. Files already there
# that match their pins are not fetched again.
set -euo pipefail

K3S_VERSION=v1.36.8+k3s1
K3S_COMMIT=2c13f9f24824bc4d900a9e7f62348f7634b769f1
K3S_SHA256=6f549a6b19f92a3626de9490ac63ae5286504e42de05aca58de85a7d95ac0ae8
K3S_IMAGES_SHA256=f4d8b877350eac327e5851826317efc9e884339d558bc842d28a112f4230b3e6
K3S_INSTALL_SHA256=46177d4c99440b4c0311b67233823a8e8a2fc09693f6c89af1a7161e152fbfad

if [ "$#" -ne 1 ]; then
  echo "usage: $0 <output-dir>" >&2
  exit 2
fi
if [ "$(uname -m)" != x86_64 ]; then
  echo "fetch.sh: MICA's packages are amd64 only, not $(uname -m)" >&2
  exit 1
fi
mkdir -p "$1"
out=$(cd "$1" && pwd)

# download <url> <sha256> <file>, retried as tooling/firecracker/fetch.sh retries.
download() {
  local file="$out/$3" got
  if [ -f "$file" ] && [ "$(sha256sum "$file" | cut -d' ' -f1)" = "$2" ]; then return; fi
  rm -f "$file" "$file.part"
  curl --fail --silent --show-error --location --connect-timeout 30 --retry 7 --retry-all-errors \
    --output "$file.part" "$1" || { echo "fetch.sh: downloading $1 failed" >&2; exit 1; }
  got=$(sha256sum "$file.part" | cut -d' ' -f1)
  if [ "$got" != "$2" ]; then
    echo "fetch.sh: $1 has SHA-256 $got, not the pinned $2" >&2
    exit 1
  fi
  mv "$file.part" "$file"
}

assets=https://github.com/k3s-io/k3s/releases/download/${K3S_VERSION/+/%2B}
download "$assets/k3s" "$K3S_SHA256" k3s
download "$assets/k3s-airgap-images-amd64.tar.zst" "$K3S_IMAGES_SHA256" k3s-airgap-images-amd64.tar.zst
download "https://raw.githubusercontent.com/k3s-io/k3s/$K3S_COMMIT/install.sh" "$K3S_INSTALL_SHA256" install.sh
chmod 0755 "$out/k3s" "$out/install.sh"
echo "fetch.sh: k3s $K3S_VERSION, its images and its install script, from their pins"
