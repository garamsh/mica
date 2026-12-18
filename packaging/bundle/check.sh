#!/usr/bin/env bash
# check.sh checks the install bundle's files of a release (ADR 0178) against its version:
#
#   check.sh <version> <bundle dir> [<image prefix>]
#
# <bundle dir> is what `make bundle` wrote. The chart's version is the tag without its v and its
# appVersion the tag, and the rendered manifests name mvm-node and mvm-controller at the tag, so a
# release's chart, manifests and images come from one version. The manifests name the repository
# of each of the two images under <image prefix>, the registry the release pushes to, when it is
# given: a registry that moved is a change of the chart's values, and the release fails until it is
# made. The gateway's image is the sluice release the chart pins (gateway.image.tag, which
# SLUICE_VERSION of the Makefile names), not the tag of this release. It prints what it found.
set -euo pipefail

if [ "$#" -lt 2 ] || [ "$#" -gt 3 ]; then
  echo "usage: $0 <version> <bundle dir> [<image prefix>]" >&2
  exit 2
fi
version=$1
dir=$2
prefix=${3:-}
fail() { echo "bundle check: $*" >&2; exit 1; }

chart=$dir/mvmd-chart-$version.tgz
manifests=$dir/mvmd-manifests-$version.yaml
[ -f "$chart" ] || fail "$chart is missing"
[ -f "$manifests" ] || fail "$manifests is missing"
ls "$dir"/mvmd-shim-talos-extension-"$version"-linux-*.oci.tar >/dev/null 2>&1 || fail "the Talos extension of $version is missing from $dir"

meta=$(tar -xzOf "$chart" mvmd/Chart.yaml)
got=$(printf '%s\n' "$meta" | sed -n 's/^version: *//p')
[ "$got" = "${version#v}" ] || fail "the chart's version is \"$got\", not ${version#v}"
got=$(printf '%s\n' "$meta" | sed -n 's/^appVersion: *"\{0,1\}\([^"]*\)"\{0,1\}$/\1/p')
[ "$got" = "$version" ] || fail "the chart's appVersion is \"$got\", not $version"

for name in mvm-node mvm-controller; do
  refs=$(grep -E "^ *image: .*/$name:" "$manifests" | sed 's/^ *image: *"\{0,1\}\([^"]*\)"\{0,1\}$/\1/' | sort -u)
  [ -n "$refs" ] || fail "the manifests name no image $name"
  [ "$(printf '%s\n' "$refs" | wc -l)" -eq 1 ] || fail "the manifests name $name more than once, differently: $refs"
  case "$refs" in
    */"$name:$version") ;;
    *) fail "the manifests name $refs, not $name:$version" ;;
  esac
  if [ -n "$prefix" ] && [ "$refs" != "$prefix/$name:$version" ]; then
    fail "the manifests name $refs, not $prefix/$name:$version: the chart's values name another registry than the release pushes to"
  fi
  echo "bundle check: $refs"
done
if grep -q 'tls.key:' "$manifests"; then fail "$manifests holds a private key"; fi
echo "bundle check: chart $(basename "$chart") is version ${version#v}, appVersion $version"
