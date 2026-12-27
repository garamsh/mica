#!/bin/bash
# Fetches the pinned Cloud Hypervisor binary the Driver's tests boot, from its release and verified by
# SHA-256 before it is used (ADR 0010, driver.md). The guest kernel is the one
# tooling/firecracker/fetch.sh pins, and `make test-cloud-hypervisor` runs that script for it, so
# the kernel is pinned in one place. A version moves by editing its url and digests here, in a pull
# request that reruns `make test-cloud-hypervisor`; the digests below are the ones the GitHub
# release lists for each asset (it publishes no SHA256SUMS file), checked against the files as
# downloaded. The host supplies bash, curl and sha256sum.
#
# Moved by: the PM, who reviews these pins monthly against the project's releases and security
# advisories, and at once when an advisory names the pinned version (driver.md). No bot proposes it.
#
# Usage: fetch.sh <output-dir> [<version>]
# <version> is an earlier Cloud Hypervisor this script pins below; without it, the current one is
# fetched, and every version of CLOUD_HYPERVISOR_RESTORES into <output-dir>/restores/<version>/ beside
# it. FETCH_DL, in the environment, keeps the downloads of every version in one directory; it is
# <output-dir>/dl.
# <output-dir> keeps the downloads in dl/ and receives cloud-hypervisor and inputs.env, which names
# the binary with the digest pinned here and not the one read back from the file, so a test that
# checks the file against it checks it against the pin, and names the version. It also receives
# cloud-hypervisor-notices/, the licence texts of the release's tag that the binary's licence names
# (LICENSES/Apache-2.0.txt and LICENSES/BSD-3-Clause.txt; cloud-hypervisor/Cargo.toml declares
# "Apache-2.0 AND BSD-3-Clause"), each verified by its own pin, which the mica-vmm-cloud-hypervisor
# package installs beside the binary (ADR 0090); the release publishes no notice file of its own. A
# file already there that matches its pin is not fetched again.
set -euo pipefail

# Cloud Hypervisor v54.0, the statically linked build.
CLOUD_HYPERVISOR_VERSION=v54.0
CLOUD_HYPERVISOR_URL_BASE=https://github.com/cloud-hypervisor/cloud-hypervisor/releases/download/$CLOUD_HYPERVISOR_VERSION
CLOUD_HYPERVISOR_SHA256_x86_64=4f4f98a3d661a40f3e5272627cc895a1b2e525f2f6bedf5f895f9cd21ba5c65b
CLOUD_HYPERVISOR_SHA256_aarch64=e8a6d9786ea678e739f1a386682846e93742dcb9c7b6e3e0c62e3bda6cff0ef3
CLOUD_HYPERVISOR_ASSET_x86_64=cloud-hypervisor-static
CLOUD_HYPERVISOR_ASSET_aarch64=cloud-hypervisor-static-aarch64
# The licence texts at the tag, the same for both architectures, as fetched from the tag's tree.
CLOUD_HYPERVISOR_NOTICE_URL_BASE=https://raw.githubusercontent.com/cloud-hypervisor/cloud-hypervisor/$CLOUD_HYPERVISOR_VERSION/LICENSES
CLOUD_HYPERVISOR_NOTICES="Apache-2.0.txt BSD-3-Clause.txt"
CLOUD_HYPERVISOR_APACHE_2_0_TXT_SHA256=cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30
CLOUD_HYPERVISOR_BSD_3_CLAUSE_TXT_SHA256=a6d3ebd1c2f37d4fd83d0676621f695fc0cc2d8c6e646cdbb831b46e0650c208

# The earlier versions a release restores a saved VM with, separated by spaces: the ones the minor
# release before it booted and this one does not (ADR 0234). lib/release's restored names the same
# versions, and its test fails when the two differ. Each has its pins below.
CLOUD_HYPERVISOR_RESTORES=""

# Cloud Hypervisor v53.1, which no release boots or restores: the tests make a snapshot with it, as a
# release before this one would have, and restore it (ADR 0234). Its licence texts are the files
# pinned above.
CLOUD_HYPERVISOR_SHA256_x86_64_v53_1=417d50ed34c1b7b7ec064c16f0dacb5e14124237ee235dee4d6e08e95fbd6e22
CLOUD_HYPERVISOR_SHA256_aarch64_v53_1=2ce78f5cb82ff88c7244be050495fa6b61711ce4787d5d248e7dcd7af3672fca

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
# An earlier version's pins carry its version, v53_1 for v53.1.
suffix=
restores=$CLOUD_HYPERVISOR_RESTORES
if [ -n "${2:-}" ] && [ "$2" != "$CLOUD_HYPERVISOR_VERSION" ]; then
  CLOUD_HYPERVISOR_VERSION=$2
  CLOUD_HYPERVISOR_URL_BASE=${CLOUD_HYPERVISOR_URL_BASE%/*}/$2
  CLOUD_HYPERVISOR_NOTICE_URL_BASE=${CLOUD_HYPERVISOR_NOTICE_URL_BASE%/*/*}/$2/LICENSES
  suffix=_${2//./_}
  restores=
fi
pin() {
  local name=$1_$arch$suffix
  # The asset's name is the same in every version.
  if [ "$1" = CLOUD_HYPERVISOR_ASSET ]; then
    name=$1_$arch
  fi
  if [ -z "${!name:-}" ]; then
    echo "fetch.sh: no pin $name for Cloud Hypervisor $CLOUD_HYPERVISOR_VERSION" >&2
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

bin_sha256=$(pin CLOUD_HYPERVISOR_SHA256)
if digest_is "$out/cloud-hypervisor" "$bin_sha256"; then
  echo "fetch.sh: $out/cloud-hypervisor is the pinned Cloud Hypervisor $CLOUD_HYPERVISOR_VERSION"
else
  # The download is kept in <output-dir>/dl, which the pipeline keeps between runs. curl retries
  # at most 5 attempts, waiting 1, 2, 4 and 8 seconds between them, --retry-all-errors including an
  # HTTP 5xx, which GitHub's release host returns now and then; each attempt gives up connecting
  # after 30 seconds. The project publishes no second official URL, so there is none to fall back to.
  asset=$(pin CLOUD_HYPERVISOR_ASSET)
  mkdir -p "$dl"
  file="$dl/$CLOUD_HYPERVISOR_VERSION-$asset"
  if ! digest_is "$file" "$bin_sha256"; then
    rm -f "$file" "$file.part"
    curl --fail --silent --show-error --location --connect-timeout 30 --retry 4 --retry-all-errors \
      --output "$file.part" "$CLOUD_HYPERVISOR_URL_BASE/$asset" || { echo "fetch.sh: downloading $asset failed" >&2; exit 1; }
    verified "$file.part" "$bin_sha256"
    mv "$file.part" "$file"
  fi
  verified "$file" "$bin_sha256"
  install -m 0755 "$file" "$out/cloud-hypervisor"
  echo "fetch.sh: fetched Cloud Hypervisor $CLOUD_HYPERVISOR_VERSION, SHA-256 $bin_sha256"
fi

# notice_sha256 prints the pin of a notice file: CLOUD_HYPERVISOR_<name>_SHA256, upper case, with
# "-" and "." as "_".
notice_sha256() {
  local name
  name=CLOUD_HYPERVISOR_$(printf '%s' "$1" | tr 'a-z.-' 'A-Z__')_SHA256
  echo "${!name}"
}
# Each text is kept in dl/ under the version, as the binary is, and is retried as the binary is.
for n in $CLOUD_HYPERVISOR_NOTICES; do
  sum=$(notice_sha256 "$n")
  if digest_is "$out/cloud-hypervisor-notices/$n" "$sum"; then
    continue
  fi
  mkdir -p "$dl" "$out/cloud-hypervisor-notices"
  file="$dl/$CLOUD_HYPERVISOR_VERSION-$n"
  if ! digest_is "$file" "$sum"; then
    rm -f "$file" "$file.part"
    curl --fail --silent --show-error --location --connect-timeout 30 --retry 4 --retry-all-errors \
      --output "$file.part" "$CLOUD_HYPERVISOR_NOTICE_URL_BASE/$n" || { echo "fetch.sh: downloading $n failed" >&2; exit 1; }
    verified "$file.part" "$sum"
    mv "$file.part" "$file"
  fi
  install -m 0644 "$file" "$out/cloud-hypervisor-notices/$n"
  echo "fetch.sh: fetched Cloud Hypervisor's $n, SHA-256 $sum"
done

cat >"$out/inputs.env" <<EOT
MICA_CLOUD_HYPERVISOR=$out/cloud-hypervisor
MICA_CLOUD_HYPERVISOR_SHA256=$bin_sha256
MICA_CLOUD_HYPERVISOR_VERSION=$CLOUD_HYPERVISOR_VERSION
EOT

# What a restore directory holds is what this release restores and no more.
rm -rf "$out/restores"
for v in $restores; do
  FETCH_DL=$dl "$0" "$out/restores/$v" "$v"
done
