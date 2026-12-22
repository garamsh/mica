#!/usr/bin/env bash
# talos-image-test.sh checks packaging/bundle/talos-image.sh with a skopeo and a docker that record
# their calls: the extension is copied from its OCI layout tar to <prefix>/talos/mica-shim:<version>,
# its digest joins the images list as mica-shim-talos-extension, a tag in the registry already is
# not pushed again, and a missing tar or an answer that is no digest fails.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tool=$here/talos-image.sh
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "talos-image-test: $*" >&2; exit 1; }

v=v0.4.0
prefix=registry.example/mica
sum=sha256:$(printf pushed | sha256sum | cut -d' ' -f1)
old=sha256:$(printf old | sha256sum | cut -d' ' -f1)

mkdir -p "$work/bin" "$work/release"
printf 'tar' >"$work/release/mica-shim-talos-extension-$v-linux-amd64.oci.tar"
# skopeo copy --digestfile <file> <src> <dst>: records src and dst, writes $FAKE_DIGEST
cat >"$work/bin/skopeo" <<'SH'
#!/usr/bin/env bash
echo "skopeo $*" >>"$FAKE_LOG"
printf '%s' "$FAKE_DIGEST" >"$3"
SH
# docker buildx imagetools inspect <ref> --format ...: the tag exists when FAKE_EXISTS is set
cat >"$work/bin/docker" <<'SH'
#!/usr/bin/env bash
echo "docker $*" >>"$FAKE_LOG"
[ -n "${FAKE_EXISTS:-}" ] || exit 1
printf '"%s"\n' "$FAKE_EXISTS"
SH
chmod +x "$work/bin/skopeo" "$work/bin/docker"
export PATH="$work/bin:$PATH" FAKE_LOG="$work/log"

images() { printf '{"images":[{"name":"mica-node","reference":"r/mica-node:%s","digest":"sha256:aa"}]}' "$v" >"$work/bundle.json"; }

# pushed
images
: >"$work/log"
FAKE_DIGEST=$sum "$tool" $v "$work/release" "$work/bundle.json" $prefix 2>"$work/err" >/dev/null || fail "the push failed: $(cat "$work/err")"
grep -q "^skopeo copy --digestfile .* oci-archive:$work/release/mica-shim-talos-extension-$v-linux-amd64.oci.tar docker://$prefix/talos/mica-shim:$v\$" "$work/log" \
  || fail "skopeo did not copy the tar to $prefix/talos/mica-shim:$v: $(cat "$work/log")"
[ "$(jq -r '.images | map(.name) | join(" ")' "$work/bundle.json")" = "mica-node mica-shim-talos-extension" ] || fail "the entry was not added"
[ "$(jq -r '.images[1] | "\(.reference) \(.digest)"' "$work/bundle.json")" = "$prefix/talos/mica-shim:$v $sum" ] || fail "the entry has the wrong reference or digest"

# published already: nothing is pushed, the registry's digest is taken
images
: >"$work/log"
FAKE_EXISTS=$old FAKE_DIGEST=$sum "$tool" $v "$work/release" "$work/bundle.json" $prefix >/dev/null 2>&1 || fail "the published tag failed"
! grep -q '^skopeo' "$work/log" || fail "a published tag was pushed again"
[ "$(jq -r '.images[1].digest' "$work/bundle.json")" = "$old" ] || fail "the published digest was not taken"

# an answer that is no digest, and a missing tar
images
if FAKE_DIGEST=nope "$tool" $v "$work/release" "$work/bundle.json" $prefix >/dev/null 2>&1; then fail "a bad digest was taken"; fi
[ "$(jq '.images | length' "$work/bundle.json")" = 1 ] || fail "a failed run changed the list"
if FAKE_DIGEST=$sum "$tool" v9.9.9 "$work/release" "$work/bundle.json" $prefix >/dev/null 2>&1; then fail "a missing tar was taken"; fi

echo "talos-image-test: ok"
