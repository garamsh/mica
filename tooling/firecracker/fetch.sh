#!/bin/bash
# Fetches the pinned Firecracker binary from its release, verified by SHA-256 before it is unpacked
# or used (ADR 0010, driver.md). The guest kernel the tests boot is not fetched: it is the one
# `make guest-kernel` builds. A version moves by editing its url and digests here, in a pull request
# that reruns `make test-firecracker`; the digests below are the ones its release publishes, checked
# against the files as downloaded. The host supplies bash, curl, tar and sha256sum.
#
# Moved by: the PM, who reviews these pins monthly against both projects' releases and security
# advisories, and at once when an advisory names a pinned version (driver.md). No bot proposes it.
#
# Usage: fetch.sh <output-dir> [<version>]
# <version> is an earlier Firecracker this script pins below; without it, the current one is fetched,
# and every version of FIRECRACKER_RESTORES into <output-dir>/restores/<version>/ beside it. FETCH_DL,
# in the environment, keeps the downloads of every version in one directory; it is <output-dir>/dl.
# <output-dir> keeps the download in dl/ and receives firecracker and inputs.env, which names it
# with the digest pinned here and not the one read back from the file, so a test that checks a file
# against it checks it against the pin, and names Firecracker's version. It also receives
# firecracker-notices/, the licence notices the Firecracker release tarball carries (LICENSE, NOTICE
# and THIRD-PARTY), each verified by its own pin, which the mica-vmm-firecracker package installs
# beside the binary (ADR 0090). Files already there that match their pins are not fetched again.
set -euo pipefail

# Firecracker v1.17.0. The tarball digest is the one the GitHub release lists for the asset; the
# binary's is the line of the release's own SHA256SUMS.
FIRECRACKER_VERSION=v1.17.0
FIRECRACKER_URL_BASE=https://github.com/firecracker-microvm/firecracker/releases/download/$FIRECRACKER_VERSION
FIRECRACKER_TGZ_SHA256_x86_64=06094a1108ae9e82aa4c23a775aa92758f53f1175d422270d9d6162cb9ade558
FIRECRACKER_BIN_SHA256_x86_64=99ad0f5cd0514a88aad0e9ae8cfdb3cc3b4ab9d190e1194602406c786b5de7a5
FIRECRACKER_TGZ_SHA256_aarch64=e351ebe4f7a16b5873bbd51005d2e6767103cff4d5ebc829df2d3f95a93e2256
FIRECRACKER_BIN_SHA256_aarch64=fe726e0b43c04363ac07e358be4dee982c3947c65ed3ae10c770fef5e1cd756c
# The licence notices in each tarball, the same files for both architectures: the lines of the
# release's own SHA256SUMS for ./LICENSE, ./NOTICE and ./THIRD-PARTY.
FIRECRACKER_NOTICES="LICENSE NOTICE THIRD-PARTY"
FIRECRACKER_LICENSE_SHA256=cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30
FIRECRACKER_NOTICE_SHA256=0f443af83ca8226c7ec44e2ade3a09fa3eed8c9b923b6c014b6d439816b6f1c2
FIRECRACKER_THIRD_PARTY_SHA256=a6d3ebd1c2f37d4fd83d0676621f695fc0cc2d8c6e646cdbb831b46e0650c208

# The earlier versions a release restores a saved VM with, separated by spaces: the ones the minor
# release before it booted and this one does not (ADR 0234). lib/release's restored names the same
# versions, and its test fails when the two differ. Each has its pins below.
FIRECRACKER_RESTORES=""

# Firecracker v1.16.2, which no release boots or restores: the tests make a snapshot with it, as a
# release before this one would have, and restore it (ADR 0234). Its licence notices are the files
# pinned above.
FIRECRACKER_TGZ_SHA256_x86_64_v1_16_2=32e3cdcd4081f91fe2b024a266f57dcb3b4e5fec5033e0cb22467ad7f7820bda
FIRECRACKER_BIN_SHA256_x86_64_v1_16_2=8227875ceda44177a4d501052dae4a2f9d7837362f5399f02cf0748e68418377
FIRECRACKER_TGZ_SHA256_aarch64_v1_16_2=751365040ca3dde7616c5a1d97cc1304674fae469ce02993104eab22f5961950
FIRECRACKER_BIN_SHA256_aarch64_v1_16_2=f7168507c37b2b047ea2b30433cbe4faa3986c36d1209c046fd1814118ce3d48

if [ "$#" -lt 1 ] || [ "$#" -gt 2 ]; then
  echo "usage: $0 <output-dir> [<version>]" >&2
  exit 2
fi
mkdir -p "$1"
out=$(cd "$1" && pwd)
mkdir -p "${FETCH_DL:-$out/dl}"
dl=$(cd "${FETCH_DL:-$out/dl}" && pwd)

case "$(uname -m)" in
  x86_64) arch=x86_64 ;;
  aarch64 | arm64) arch=aarch64 ;;
  *)
    echo "fetch.sh: no pins for $(uname -m)" >&2
    exit 1
    ;;
esac
# An earlier version's pins carry its version, v1_16_2 for v1.16.2.
suffix=
restores=$FIRECRACKER_RESTORES
if [ -n "${2:-}" ] && [ "$2" != "$FIRECRACKER_VERSION" ]; then
  FIRECRACKER_VERSION=$2
  FIRECRACKER_URL_BASE=${FIRECRACKER_URL_BASE%/*}/$2
  suffix=_${2//./_}
  restores=
fi
pin() {
  local name=$1_$arch$suffix
  if [ -z "${!name:-}" ]; then
    echo "fetch.sh: no pin $name for Firecracker $FIRECRACKER_VERSION" >&2
    return 1
  fi
  echo "${!name}"
}

# digest_is succeeds when the file exists and has the SHA-256.
digest_is() { [ -f "$1" ] && [ "$(sha256sum "$1" | cut -d' ' -f1)" = "$2" ]; }

# verified fails, naming the file, unless it has the SHA-256.
verified() {
  local got
  got=$(sha256sum "$1" | cut -d' ' -f1)
  if [ "$got" != "$2" ]; then
    echo "fetch.sh: $1 has SHA-256 $got, not the pinned $2" >&2
    exit 1
  fi
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# download <url> <sha256> puts the file the digest names at $downloaded: the copy kept in
# <output-dir>/dl when its digest matches, else a fresh download kept there once its digest
# matches. The digest is checked on every use, cache hits included. A download that fails is retried
# by curl, at most 8 attempts, waiting 1 second and then twice as long each time (127 seconds of
# waiting in all), --retry-all-errors including an HTTP 5xx, which a release host answers now and
# then; each attempt gives up connecting after 30 seconds. The project publishes no second official
# URL for this file, so there is none to fall back to; the pipeline keeps <output-dir>/dl between
# runs.
download() {
  local file="$dl/${1##*/}"
  mkdir -p "$dl"
  if ! digest_is "$file" "$2"; then
    rm -f "$file" "$file.part"
    curl --fail --silent --show-error --location --connect-timeout 30 --retry 7 --retry-all-errors \
      --output "$file.part" "$1" || { echo "fetch.sh: downloading $1 failed" >&2; exit 1; }
    verified "$file.part" "$2"
    mv "$file.part" "$file"
  fi
  downloaded=$file
}

# notice_sha256 prints the pin of a notice file, FIRECRACKER_<name>_SHA256 with "-" as "_".
notice_sha256() { local name=FIRECRACKER_${1//-/_}_SHA256; echo "${!name}"; }

fc_bin_sha256=$(pin FIRECRACKER_BIN_SHA256)
have=1
digest_is "$out/firecracker" "$fc_bin_sha256" || have=0
for n in $FIRECRACKER_NOTICES; do
  digest_is "$out/firecracker-notices/$n" "$(notice_sha256 "$n")" || have=0
done
if [ "$have" = 1 ]; then
  echo "fetch.sh: $out/firecracker is the pinned Firecracker $FIRECRACKER_VERSION, with its notices"
else
  tgz=firecracker-$FIRECRACKER_VERSION-$arch.tgz
  download "$FIRECRACKER_URL_BASE/$tgz" "$(pin FIRECRACKER_TGZ_SHA256)"
  release=release-$FIRECRACKER_VERSION-$arch
  members=("$release/firecracker-$FIRECRACKER_VERSION-$arch")
  for n in $FIRECRACKER_NOTICES; do
    members+=("$release/$n")
  done
  tar -xzf "$downloaded" -C "$work" "${members[@]}"
  verified "$work/$release/firecracker-$FIRECRACKER_VERSION-$arch" "$fc_bin_sha256"
  for n in $FIRECRACKER_NOTICES; do
    verified "$work/$release/$n" "$(notice_sha256 "$n")"
  done
  install -m 0755 "$work/$release/firecracker-$FIRECRACKER_VERSION-$arch" "$out/firecracker"
  mkdir -p "$out/firecracker-notices"
  for n in $FIRECRACKER_NOTICES; do
    install -m 0644 "$work/$release/$n" "$out/firecracker-notices/$n"
  done
  echo "fetch.sh: fetched Firecracker $FIRECRACKER_VERSION, SHA-256 $fc_bin_sha256, with its notices"
fi

{
  echo "MICA_FIRECRACKER=$out/firecracker"
  echo "MICA_FIRECRACKER_SHA256=$fc_bin_sha256"
  echo "MICA_FIRECRACKER_VERSION=$FIRECRACKER_VERSION"
} >"$out/inputs.env"

# What a restore directory holds is what this release restores and no more.
rm -rf "$out/restores"
for v in $restores; do
  FETCH_DL=$dl "$0" "$out/restores/$v" "$v"
done
