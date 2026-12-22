#!/usr/bin/env bash
# bundle-test.sh checks the install bundle's files of a release without a tag and without publishing
# anything: `make release-bundle` for a pre-release version lists the chart, the manifests and the
# Talos extension in the release index entry, SHA256SUMS lists them, the chart and the manifests
# name that version, and packaging/bundle/check.sh refuses a bundle of another version or of another
# registry. The images need Docker and the release's packages, and are built by images.sh.
set -euo pipefail

root=$(cd "$(dirname "$0")/../.." && pwd)
cd "$root"
version=v0.0.1-bundletest.1
fail() { echo "bundle-test: $*" >&2; exit 1; }

make release-bundle VERSION="$version" >"${TMPDIR:-/tmp}/bundle-test.out" 2>&1 \
  || { cat "${TMPDIR:-/tmp}/bundle-test.out" >&2; fail "make release-bundle failed"; }
rm -f "${TMPDIR:-/tmp}/bundle-test.out"
dir=build/bundle

want="mica-chart-$version.tgz mica-manifests-$version.yaml mica-shim-talos-extension-$version-linux-amd64.oci.tar"
got=$(jq -r '.releases[0].files | map(.name) | join(" ")' "$dir/index.json")
[ "$got" = "$want" ] || fail "the index entry lists \"$got\", not \"$want\""
[ "$(jq -r '.releases[0] | "\(.version) \(.prerelease)"' "$dir/index.json")" = "$version true" ] || fail "the entry is not the pre-release"
[ "$(wc -l <"$dir/SHA256SUMS")" -eq 3 ] || fail "SHA256SUMS does not list three files"
(cd "$dir" && sha256sum --check --quiet SHA256SUMS) || fail "SHA256SUMS does not match the files"
echo "bundle-test: the entry lists the $(wc -l <"$dir/SHA256SUMS") files of $version and SHA256SUMS holds"

# a bundle of another version, and of another registry, is refused
if packaging/bundle/check.sh v0.0.2 "$dir" >/dev/null 2>&1; then fail "a bundle of $version was taken for v0.0.2"; fi
if packaging/bundle/check.sh "$version" "$dir" registry.example/other >/dev/null 2>&1; then fail "another registry was taken"; fi
packaging/bundle/check.sh "$version" "$dir" registry.garam.sh/mica >/dev/null || fail "the default registry was refused"

# the repository's chart keeps its development version: a release changes the package alone
grep -q '^version: 0.0.0-dev$' deploy/helm/mica/Chart.yaml || fail "deploy/helm/mica/Chart.yaml does not keep 0.0.0-dev"

echo "bundle-test: ok"
