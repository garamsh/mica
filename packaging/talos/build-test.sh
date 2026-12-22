#!/usr/bin/env bash
# build-test.sh checks packaging/talos/build.sh: the image's one layer holds manifest.yaml with the
# version, the containerd handlers, the two handler configurations and the shim, executable; the
# same inputs give the same file; and a version that is not a tag is refused.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "talos-build-test: $*" >&2; exit 1; }

printf '\177ELF shim' >"$work/containerd-shim-mvmd-v2"
"$here/build.sh" v0.1.0-rc.1 amd64 "$work/containerd-shim-mvmd-v2" "$work/a" >/dev/null
"$here/build.sh" v0.1.0-rc.1 amd64 "$work/containerd-shim-mvmd-v2" "$work/b" >/dev/null
image=$work/a/mvmd-shim-talos-extension-v0.1.0-rc.1-linux-amd64.oci.tar
[ -f "$image" ] || fail "no image at $image"
cmp "$image" "$work/b/mvmd-shim-talos-extension-v0.1.0-rc.1-linux-amd64.oci.tar" || fail "the same inputs gave two images"

mkdir "$work/layout" "$work/layer"
tar -xf "$image" -C "$work/layout"
[ "$(jq -r '.manifests[0].annotations["org.opencontainers.image.ref.name"]' "$work/layout/index.json")" = v0.1.0-rc.1 ] \
  || fail "the index does not name the image by its version"
manifest=$(jq -r '.manifests[0].digest' "$work/layout/index.json")
layer=$(jq -r '.layers[0].digest' "$work/layout/blobs/sha256/${manifest#sha256:}")
tar -xzf "$work/layout/blobs/sha256/${layer#sha256:}" -C "$work/layer"

grep -qx '  version: "v0.1.0-rc.1"' "$work/layer/manifest.yaml" || fail "manifest.yaml does not carry the version"
for handler in mvmd-light mvmd-computer; do
  [ "$(jq -r .runtimeHandler "$work/layer/rootfs/usr/local/share/mvmd/shim/$handler.json")" = "$handler" ] \
    || fail "$handler.json does not name its handler"
  grep -q "ConfigPath = \"/usr/local/share/mvmd/shim/$handler.json\"" "$work/layer/rootfs/etc/cri/conf.d/20-mvmd.part" \
    || fail "the containerd handler $handler does not name its configuration"
  sed -n "/runtimes.$handler]/,/runtimes.$handler.options]/p" "$work/layer/rootfs/etc/cri/conf.d/20-mvmd.part" \
    | grep -qx '  pod_annotations = \["sandbox.garam.sh/probes"\]' \
    || fail "the containerd handler $handler does not pass the Pod's probes annotation"
done
[ -x "$work/layer/rootfs/usr/local/bin/containerd-shim-mvmd-v2" ] || fail "the shim is not executable in the image"
cmp "$work/containerd-shim-mvmd-v2" "$work/layer/rootfs/usr/local/bin/containerd-shim-mvmd-v2" || fail "the shim in the image is not the one given"

if "$here/build.sh" 0.1.0 amd64 "$work/containerd-shim-mvmd-v2" "$work/c" 2>/dev/null; then
  fail "a version without v was accepted"
fi
echo "talos-build-test: the extension image of v0.1.0-rc.1 holds the shim, its handlers and their configurations, and builds the same twice"
