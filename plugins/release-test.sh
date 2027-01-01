#!/usr/bin/env bash
# release-test.sh checks plugins/release.sh without a node: build's dry run names the resolve check
# and then every default plugin of ADR 0122 item 14, and wayland, once, built on both bases by digest with the
# runtime socket, the layout and the mkfs.erofs given, and each option it pins is one its Feature declares; IDS
# chooses the plugins; tags names each plugin's tag on each base as lib/plugin's Tag does; push turns
# what a stand-in mica plugin push prints into <prefix>/<id>@<digest> lines, and fails on a line
# without a digest or a layout that pushed nothing.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

fail() { echo "release-test: $*" >&2; exit 1; }

DRY_RUN=1 MKFS_EROFS=/m/mkfs.erofs "$here/release.sh" build /run/n.sock /out >"$work/build"
ids=$(awk '{print $4}' "$work/build" | xargs -n1 basename | sort | tr '\n' ' ')
[ "$ids" = "display docker elements git-trailer go node python resolve-check rust sound wayland " ] || fail "build names the plugins $ids"
read -r _ _ _ first _ <"$work/build"
[ "$(basename "$first")" = resolve-check ] || fail "build begins with $first, not the resolve check"
grep -q -- '--option hosts=deb.debian.org ' "$work/build" || fail "the resolve check does not resolve deb.debian.org first"
while read -r line; do
  read -r _ _ _ feature _ <<<"$line"
  id=$(basename "$feature")
  bases=$(grep -oE -- '--base [^ ]+' <<<"$line" | cut -d' ' -f2 | tr '\n' ' ')
  [[ $bases =~ ^docker\.io/library/debian@sha256:[0-9a-f]{64}\ docker\.io/library/ubuntu@sha256:[0-9a-f]{64}\ $ ]] \
    || fail "$id is built on $bases, not debian and ubuntu by digest"
  for want in "--runtime /run/n.sock" "--egress-control /run/sluice.sock" "--egress-listen 10.77.255.1" "--output /out/$id" "--mkfs-erofs /m/mkfs.erofs"; do
    [[ " $line " == *" $want "* ]] || fail "$id's build lacks $want: $line"
  done
  { grep -oE -- '--option [^= ]+' <<<"$line" || true; } | cut -d' ' -f2 | while read -r option; do
    python3 -I -c 'import json, sys; sys.exit(sys.argv[2] not in json.load(open(sys.argv[1])).get("options", {}))' \
      "$here/$id/devcontainer-feature.json" "$option" || fail "$id pins the option $option, which its Feature does not declare"
  done
done <"$work/build"
grep -q -- '--service /usr/local/bin/mica-docker' "$work/build" || fail "docker's build names no mica-docker service"
[ "$(grep -oE -- '--service /usr/local/bin/mica-display-[a-z]+' "$work/build" | cut -d' ' -f2 | tr '\n' ' ')" = \
  "/usr/local/bin/mica-display-screen /usr/local/bin/mica-display-wm /usr/local/bin/mica-display-vnc /usr/local/bin/mica-display-web /usr/local/bin/mica-display-monitor /usr/local/bin/mica-display-pointer /usr/local/bin/mica-display-keyboard " ] \
  || fail "display's services are not the screen, wm, vnc, web and the three drivers in order"
[ "$(grep -oE -- '--service /usr/local/bin/mica-sound-[a-z]+' "$work/build" | cut -d' ' -f2 | tr '\n' ' ')" = "/usr/local/bin/mica-sound-speaker /usr/local/bin/mica-sound-microphone " ] \
  || fail "sound's services are not its two drivers"
[ "$(grep -oE -- '--service /usr/local/bin/mica-wayland-[a-z]+' "$work/build" | cut -d' ' -f2 | tr '\n' ' ')" = \
  "/usr/local/bin/mica-wayland-screen /usr/local/bin/mica-wayland-monitor /usr/local/bin/mica-wayland-pointer /usr/local/bin/mica-wayland-keyboard " ] \
  || fail "wayland's services are not the screen and the three drivers in order"
grep -q -- '--service /usr/local/bin/mica-elements' "$work/build" || fail "elements' build names no mica-elements service"
[ "$(grep -oE -- '--listen [^ ]+' "$work/build" | cut -d' ' -f2 | tr '\n' ' ')" = "unix:/var/run/docker.sock tcp:5900 tcp:6080 " ] \
  || fail "docker is not declared to listen on its socket, and display on 5900 and 6080"

tags=$("$here/release.sh" tags r.example/plugins/ | tr '\n' ' ')
for id in node python go rust docker display sound elements git-trailer; do
  version=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["version"])' "$here/$id/devcontainer-feature.json")
  for want in "r.example/plugins/$id:$version-debian-12-amd64" "r.example/plugins/$id:$version-ubuntu-24.04-amd64"; do
    [[ " $tags" == *" $want "* ]] || fail "tags lacks $want: $tags"
  done
done
[ "$(wc -w <<<"$tags")" -eq 18 ] || fail "tags printed $(wc -w <<<"$tags") tags, not 18"
[[ $tags != *wayland* ]] || fail "tags names wayland, which no release publishes"
[ "$(IDS="go display" DRY_RUN=1 "$here/release.sh" build /s /o | tail -n +2 | awk '{print $4}' | xargs -n1 basename | tr '\n' ' ')" = "go display " ] \
  || fail "IDS does not choose the plugins built"

# The stand-in mica prints what plugin push prints for two bases, or $PUSHED when it is set.
mkdir -p "$work/bin"
cat >"$work/bin/mica" <<'STUB'
#!/bin/sh
if [ -n "${PUSHED+set}" ]; then printf '%s' "$PUSHED"; exit 0; fi
printf '%s:1.0.0-debian-12-amd64 sha256:%064d unsigned\n%s:1.0.0-ubuntu-24.04-amd64 sha256:%064d unsigned\n' "$4" 1 "$4" 2
STUB
chmod +x "$work/bin/mica"
mkdir -p "$work/layouts"
PATH="$work/bin:$PATH" "$here/release.sh" push "$work/layouts" r.example/plugins/ >"$work/pushed"
[ "$(wc -l <"$work/pushed")" -eq 18 ] || fail "push printed $(wc -l <"$work/pushed") plugins, not 18"
if grep wayland "$work/pushed"; then fail "push pushed wayland, which no release publishes"; fi
grep -qx "r.example/plugins/node@sha256:$(printf '%064d' 2)" "$work/pushed" || fail "push printed $(head -2 "$work/pushed")"
if PATH="$work/bin:$PATH" PUSHED=$'r/node:1 notadigest unsigned\n' "$here/release.sh" push "$work/layouts" r >/dev/null 2>&1; then
  fail "push took a line without a digest"
fi
if PATH="$work/bin:$PATH" PUSHED='' "$here/release.sh" push "$work/layouts" r >/dev/null 2>&1; then
  fail "push took a layout that pushed nothing"
fi

# node-config sets the socket, the state directory and the egress gateway in the template, and fails on a
# template that makes no configuration.
mkdir -p "$work/node"
echo '{"socket": {"mode": "0600"}, "image_store": {}, "network": {}}' >"$work/node/template.json"
"$here/release.sh" node-config "$work/node"
jq -e --arg d "$work/node" '.socket.path == $d + "/micad.sock" and .state_dir == $d + "/state" and .layers.directory == $d + "/layers"
  and .shared_memory.directory == $d + "/shared-memory" and .network.gateway == {address: "10.77.255.1", http_port: 3180, tls_port: 3443, dns_port: 3053, tcp_port: 3181, ports: [3128, 3129]} and .socket.mode == "0600"' "$work/node/config.json" >/dev/null \
  || fail "node-config wrote $(cat "$work/node/config.json")"
: >"$work/node/template.json"
if "$here/release.sh" node-config "$work/node" >/dev/null 2>&1; then
  fail "node-config took an empty template"
fi

echo "release-test: release.sh builds the resolve check and then the nine default plugins and wayland on both bases with their pinned options and services, and push names each plugin it pushed by digest, and node-config writes the node's configuration"
