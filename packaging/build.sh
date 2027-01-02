#!/bin/bash
# Builds the .deb, the .rpm and the Arch package (.pkg.tar.zst) of every package of packaging/nfpm
# with the nfpm that tooling/nfpm pins (ADR 0080, ADR 0086), from the programs and the guest files
# in <inputs>, into <out>. <inputs> holds
# bin/ (micad, micad-supervisor, mica, containerd-shim-mica-v2),
# guest/ (vmlinux, kernel.config, guest-initrd.cpio, converter-initrd.cpio) and the VMMs as
# tooling/firecracker/fetch.sh and tooling/cloud-hypervisor/fetch.sh verified them against their
# pins (ADR 0090): vmm/firecracker/ (firecracker, LICENSE, NOTICE, THIRD-PARTY and version, the
# upstream tag) and vmm/cloud_hypervisor/ (cloud-hypervisor, Apache-2.0.txt, BSD-3-Clause.txt and
# version). Each may hold the earlier versions this release restores a saved VM with (ADR 0234),
# restores/<version>/<binary>, which the VMM's package installs beside its own and its vmm.json
# names; their licence notices are the ones above, which fetch.sh verified them against. The script
# writes guest.json, which names each guest file by its path on the host and
# its SHA-256, SOURCES, which says where the kernel's source is, and each VMM's vmm.json, which
# names its binary by its path on the host, its SHA-256 and the upstream version, beside copies of
# them. Every file is dated SOURCE_DATE_EPOCH of image/build.env, so the packages do not depend on
# when the inputs were made.
#
# Usage: build.sh <version> <inputs> <out>
# RELEASES_URL, in the environment, is where the release store serves a release's files, without the
# version: SOURCES names <RELEASES_URL>/<version>/ (ADR 0095). It has no default here.
# <version> is the release's tag, v and a semantic version, such as v0.1.0 or v0.1.0-rc.1; a
# pre-release starts with a letter, which pacman needs to sort it before the release.
set -euo pipefail

if [ "$#" -ne 3 ]; then
  echo "usage: $0 <version> <inputs> <out>" >&2
  exit 2
fi
version=$1
: "${RELEASES_URL:?packages: RELEASES_URL is not set; it is the address the files of a release are served at, without the version}"
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/.." && pwd)
inputs=$(cd "$2" && pwd)
mkdir -p "$3"
out=$(cd "$3" && pwd)

if ! printf '%s' "$version" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z][0-9A-Za-z.]*)?$'; then
  echo "packages: the version $version is not v and a semantic version with no build metadata and no pre-release that starts with a digit" >&2
  exit 1
fi
# The versions the packages take, which the dependencies between them name exactly. In a .deb and
# an .rpm a pre-release's "-" is "~", which sorts before the release, and rpm adds the release 1.
# pacman has no "~": the pre-release follows the version with nothing between, so 0.1.0rc.1, and
# pacman's vercmp sorts a version that goes on with a letter before the one that ends there; the
# package's release is 1 (ADR 0086).
plain=${version#v}
export DEB_VERSION=${plain/-/\~}
export RPM_VERSION=$DEB_VERSION-1
arch_pkgver=${plain/-/}
export ARCH_VERSION=$arch_pkgver-1

# shellcheck source=../image/build.env
. "$root/image/build.env"
# shellcheck source=../image/pkgs/kernel/pin.env
. "$root/image/pkgs/kernel/pin.env"

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/in/bin" "$work/in/guest" "$work/in/vmm/firecracker" "$work/in/vmm/cloud_hypervisor"
for f in bin/micad bin/micad-supervisor bin/mica bin/containerd-shim-mica-v2 \
  guest/vmlinux guest/kernel.config guest/guest-initrd.cpio guest/converter-initrd.cpio \
  vmm/firecracker/firecracker vmm/firecracker/LICENSE vmm/firecracker/NOTICE vmm/firecracker/THIRD-PARTY \
  vmm/firecracker/version vmm/cloud_hypervisor/cloud-hypervisor vmm/cloud_hypervisor/Apache-2.0.txt \
  vmm/cloud_hypervisor/BSD-3-Clause.txt vmm/cloud_hypervisor/version; do
  if [ ! -f "$inputs/$f" ]; then
    echo "packages: $inputs/$f is missing" >&2
    exit 1
  fi
  cp "$inputs/$f" "$work/in/$f"
done

guest=/usr/lib/mica/guest
sum() { sha256sum "$work/in/guest/$1" | cut -d' ' -f1; }
cat >"$work/in/guest/guest.json" <<EOF
{
  "kernels": {"default": {"path": "$guest/kernels/naru/vmlinux", "sha256": "$(sum vmlinux)"}},
  "default_kernel": "default",
  "guest_initrd": {"path": "$guest/guest-initrd.cpio", "sha256": "$(sum guest-initrd.cpio)"},
  "converter_initrd": {"path": "$guest/converter-initrd.cpio", "sha256": "$(sum converter-initrd.cpio)"}
}
EOF
# Each VMM's manifest, under the name its directory has in /usr/lib/mica/vmm, which is the key of
# micad's configuration whose binary it is and the one the template reads it as (ADR 0090).
vmm_version() {
  local v
  v=$(cat "$work/in/vmm/$1/version")
  if ! printf '%s' "$v" | grep -Eq '^v[0-9][0-9A-Za-z.]*$'; then
    echo "packages: vmm/$1/version holds \"$v\", not a tag" >&2
    exit 1
  fi
  echo "$v"
}
FIRECRACKER_VERSION=$(vmm_version firecracker)
CLOUD_HYPERVISOR_VERSION=$(vmm_version cloud_hypervisor)
export FIRECRACKER_VERSION CLOUD_HYPERVISOR_VERSION
# vmm_entry prints the members of a manifest that name the binary at vmm/<relative> of the inputs.
vmm_entry() {
  printf '"version": "%s", "path": "/usr/lib/mica/vmm/%s", "sha256": "%s"' "$1" "$2" \
    "$(sha256sum "$work/in/vmm/$2" | cut -d' ' -f1)"
}
vmm_manifest() {
  local dir=$1 bin=$2 version=$3 restores="" d v
  for d in "$inputs/vmm/$dir/restores"/*/; do
    [ -d "$d" ] || continue
    v=$(basename "$d")
    if ! printf '%s' "$v" | grep -Eq '^v[0-9][0-9A-Za-z.]*$' || [ "$v" = "$version" ]; then
      echo "packages: vmm/$dir/restores/$v is not the tag of an earlier version" >&2
      exit 1
    fi
    if [ ! -f "$d$bin" ]; then
      echo "packages: $d$bin is missing" >&2
      exit 1
    fi
    mkdir -p "$work/in/vmm/$dir/restores/$v"
    cp "$d$bin" "$work/in/vmm/$dir/restores/$v/$bin"
    restores="$restores${restores:+, }{$(vmm_entry "$v" "$dir/restores/$v/$bin")}"
  done
  printf '{%s%s}\n' "$(vmm_entry "$version" "$dir/$bin")" "${restores:+, \"restores\": [$restores]}" >"$work/in/vmm/$dir/vmm.json"
}
vmm_manifest firecracker firecracker "$FIRECRACKER_VERSION"
vmm_manifest cloud_hypervisor cloud-hypervisor "$CLOUD_HYPERVISOR_VERSION"
cat >"$work/in/guest/SOURCES" <<EOF
The guest kernel in $guest/kernels/naru/vmlinux is Linux $KERNEL_VERSION, licensed
$KERNEL_LICENSE. It was built from $KERNEL_URL
(SHA-256 $KERNEL_SHA256) with the configuration beside it, kernels/naru/config.
The release $version of MICA publishes that tarball, the configuration and the
script that built the kernel as its assets:
$RELEASES_URL/$version/
EOF

# nfpm needs a newer Go than the product's, so it alone builds with the one the go line of its
# module names, whatever GOTOOLCHAIN the caller set.
(cd "$root/tooling/nfpm" && nfpm_go=$(sed -n 's/^go /go/p' go.mod) &&
  GOWORK=off GOTOOLCHAIN=$nfpm_go go build -o "$work/nfpm" github.com/goreleaser/nfpm/v2/cmd/nfpm)

# Each package, with the units its scripts restart on an upgrade and stop on a removal, the
# sysctl.d file its post-install script applies, and the other packages' units its scripts restart
# on an upgrade and leave on a removal (ADR 0090).
packages=(
  "mica|||"
  "mica-guest|||"
  "micad|micad.service|60-mica.conf|"
  "mica-vmm-firecracker|||micad.service"
  "mica-vmm-cloud-hypervisor|||micad.service"
  "mica-node|||"
)
rm -f "$out"/*.deb "$out"/*.rpm "$out"/*.pkg.tar.zst
for p in "${packages[@]}"; do
  IFS='|' read -r name units sysctl restarts <<<"$p"
  dir=$work/pkg/$name
  mkdir -p "$dir/scripts"
  for s in postinstall preremove postremove; do
    sed -e "s|@PACKAGE@|$name|g" -e "s|@UNITS@|'$units'|g" -e "s|@SYSCTL@|'$sysctl'|g" -e "s|@RESTARTS@|'$restarts'|g" \
      "$here/scripts/$s.sh" >"$dir/scripts/$s"
    chmod 0755 "$dir/scripts/$s"
  done
  config=$here/nfpm/$name.yaml
  # A VMM package's contents are its last key, so the binaries it restores follow them.
  case $name in
    mica-vmm-firecracker) vmm=firecracker ;;
    mica-vmm-cloud-hypervisor) vmm=cloud_hypervisor ;;
    *) vmm= ;;
  esac
  if [ -n "$vmm" ]; then
    config=$dir/nfpm.yaml
    cp "$here/nfpm/$name.yaml" "$config"
    for f in "$work/in/vmm/$vmm/restores"/*/*; do
      [ -f "$f" ] || continue
      printf '  - src: %s\n    dst: /usr/lib/mica/vmm/%s/%s\n    file_info: {mode: 0755}\n' \
        "$f" "$vmm" "${f#"$work/in/vmm/$vmm/"}" >>"$config"
    done
  fi
  for format in deb rpm archlinux; do
    pkg_version=$DEB_VERSION
    if [ "$format" = archlinux ]; then
      pkg_version=$arch_pkgver
    fi
    (cd "$dir" && INPUTS=$work/in PACKAGING=$here PKG_VERSION=$pkg_version "$work/nfpm" package \
      --config "$config" --packager "$format" --target "$out/" >/dev/null)
  done
done

n=$(find "$out" -maxdepth 1 \( -name '*.deb' -o -name '*.rpm' -o -name '*.pkg.tar.zst' \) | wc -l)
echo "packages: $n package file(s) for $version in $out, selected by listing its .deb, .rpm and .pkg.tar.zst files" >&2
if [ "$n" -ne $((3 * ${#packages[@]})) ]; then
  echo "packages: expected $((3 * ${#packages[@]}))" >&2
  exit 1
fi
