#!/usr/bin/env bash
# release.sh builds and publishes the default plugins every release publishes (ADR 0122 item 14):
# node, python, go, rust, docker, display, sound, elements and git-trailer, each from its Feature in plugins/<id>/ with its
# options and services pinned below, on each base below, amd64 only. It builds wayland too, which no
# release publishes, so that it is tested as they are.
#
#   release.sh node-start <dir>   starts micad as root on this KVM host from the release's installed
#                                 packages, its state and socket under <dir>, and arms its fencing
#                                 deadline for the build with the grpcurl at $GRPCURL (ADR 0162). A VM
#                                 attaches the plugin layers of <dir>/layers. $DRIVER is firecracker,
#                                 the default, or cloud-hypervisor, whose package the host then has.
#   release.sh node-config <dir> <resolver>...
#                                 writes <dir>/config.json from <dir>/template.json, the part of
#                                 node-start that needs neither root nor KVM.
#   release.sh node-stop <dir>    stops that micad.
#   release.sh build <socket> <layouts>
#                                 builds each plugin on every base through the runtime API at
#                                 <socket> into the OCI image layout <layouts>/<id> (mica plugin
#                                 build), the EROFS made with $MKFS_EROFS, the converter's pinned
#                                 mkfs.erofs that make erofs-utils builds. It builds the resolve
#                                 check of plugins/resolve-check into <layouts>/resolve-check first,
#                                 which nothing pushes. The plugins display, sound, elements and
#                                 wayland take the device driver make device-driver built.
#   release.sh tags <prefix>      prints the tag every plugin of this release is published under,
#                                 <prefix>/<id>:<Feature version>-<os ID>-<VERSION_ID>-amd64, which
#                                 lib/plugin's Tag names (ADR 0182). A tag publishes once: a plugin
#                                 whose tags are all published is not built again, and a change to
#                                 what a plugin holds is a new version of its Feature.
#   release.sh push <layouts> <prefix>
#                                 pushes each layout to <prefix>/<id> (mica plugin push) and prints
#                                 each plugin pushed as <prefix>/<id>@<digest>, which the workflow
#                                 signs.
#
# IDS, a space-separated list, names the plugins build and push act on: by default build takes all, and
# push those a release publishes. With
# DRY_RUN=1, build and push print each mica command instead of running it.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)

# The bases, by the digest of their image index, and the end of the tag a plugin built on each is
# published under; moved by the PM with the Features' versions.
bases=(
  docker.io/library/debian@sha256:b67460dbc208490b4a9bc304fbf64bdbba683ac535343686e2fe5639eeffd9e6 # bookworm
  docker.io/library/ubuntu@sha256:b70dd3c4c01054b2d52f59986b17a9b070612a0a8eee1bc8a8dde885bd120e18 # 24.04
)
suffixes=(debian-12-amd64 ubuntu-24.04-amd64)
all=(node python go rust docker display sound elements git-trailer)
unpublished=(wayland)
# Each plugin's options and services, as mica plugin build's flags. A service is named by its path, since
# the PATH it is looked up in is that of the container the plugin is given to.
declare -A flags=(
  [node]="--option version=26"
  [python]="--option version=3.14.11+20261215"
  [go]="--option version=1.27.5"
  [rust]="--option version=1.100.1"
  [docker]="--service /usr/local/bin/mica-docker --listen unix:/var/run/docker.sock"
  [display]="--option resolution=1280x800 --option depth=24 --service /usr/local/bin/mica-display-screen --service /usr/local/bin/mica-display-wm --service /usr/local/bin/mica-display-vnc --service /usr/local/bin/mica-display-web --service /usr/local/bin/mica-display-monitor --service /usr/local/bin/mica-display-pointer --service /usr/local/bin/mica-display-keyboard --listen tcp:5900 --listen tcp:6080"
  [sound]="--service /usr/local/bin/mica-sound-speaker --service /usr/local/bin/mica-sound-microphone"
  [elements]="--service /usr/local/bin/mica-elements"
  [git-trailer]=""
  [wayland]="--option resolution=1280x800 --service /usr/local/bin/mica-wayland-screen --service /usr/local/bin/mica-wayland-monitor --service /usr/local/bin/mica-wayland-pointer --service /usr/local/bin/mica-wayland-keyboard"
)
# The names the Features download from, which build's resolve check resolves first.
resolved=(deb.debian.org archive.ubuntu.com nodejs.org dl.google.com static.rust-lang.org download.docker.com github.com)
# The builder VM's disk: rust and docker need more than the default.
declare -A disk=([rust]=$((24 << 30)) [docker]=$((24 << 30)))

fail() { echo "release: $*" >&2; exit 1; }

mica() {
  if [ -n "${DRY_RUN:-}" ]; then
    echo "mica $*"
  else
    command mica "$@"
  fi
}

# node_template makes the packaged template, on stdin, one of a driver, as docs/operations/install.md has an
# operator do.
node_template() {
  case $1 in
    firecracker) cat ;;
    cloud-hypervisor)
      sed -e 's/"driver": "firecracker"/"driver": "cloud-hypervisor"/' -e 's/"firecracker": {/"cloud_hypervisor": {/' \
        -e 's/\.vmm\.firecracker\./.vmm.cloud_hypervisor./g'
      ;;
    *) fail "the driver \"$1\" is neither firecracker nor cloud-hypervisor" ;;
  esac
}

# node_config writes <dir>/config.json from <dir>/template.json with the socket and state under <dir>
# and the given resolvers. jq reads the template on stdin: after --args every argument is a
# positional string, a file named there is not read.
node_config() {
  local dir=$1
  shift
  # The image cache is on the runner's disk, whose file system takes no fs-verity.
  jq --arg socket "$dir/micad.sock" --arg state "$dir/state" --arg layers "$dir/layers" --arg memory "$dir/shared-memory" --args \
    '.socket.path = $socket | .state_dir = $state | .layers.directory = $layers | .image_store.integrity = "digest-at-pull"
     | .shared_memory = {directory: $memory, max_bytes: 536870912}
     | .network.resolvers = $ARGS.positional' "$@" <"$dir/template.json" >"$dir/config.json"
  [ -s "$dir/config.json" ] || fail "the micad configuration at $dir/config.json is empty"
}

# forward_taps inserts (-I) or deletes (-D) the iptables rules that accept what the builder VMs'
# taps, mcad<suffix> (daemon/internal/hostnet), forward. Docker sets the FORWARD chain's policy to
# drop, as on a GitHub runner, and a packet is forwarded only when every table's forward hook accepts
# it: a VM's packet micad's own nftables rules let through is dropped there. Those rules still decide
# what a VM reaches.
forward_taps() {
  local op=$1 way
  command -v iptables >/dev/null || return 0
  for way in -i -o; do
    if [ "$op" = -I ]; then
      iptables -C FORWARD "$way" 'mcad+' -j ACCEPT 2>/dev/null || iptables -I FORWARD "$way" 'mcad+' -j ACCEPT
    else
      iptables -D FORWARD "$way" 'mcad+' -j ACCEPT 2>/dev/null || true
    fi
  done
}

node_start() {
  local dir=$1 driver=${DRIVER:-firecracker} upstream=()
  [ -n "${GRPCURL:-}" ] || fail "GRPCURL names no grpcurl"
  mkdir -p "$dir/state" "$dir/layers" /sys/fs/cgroup/mica-supervisors
  sysctl -qw net.ipv4.ip_forward=1
  forward_taps -I
  # The guest's resolvers are the host's upstream ones: systemd-resolved's stub on the loopback is
  # not reachable from a VM.
  mapfile -t upstream < <(awk '$1 == "nameserver" && $2 !~ /^127\./ { print $2 }' \
    /run/systemd/resolve/resolv.conf /etc/resolv.conf 2>/dev/null | sort -u)
  [ ${#upstream[@]} -gt 0 ] || fail "the host has no upstream resolver for the builder VMs"
  node_template "$driver" </usr/share/mica/micad.json.tmpl >"$dir/micad.json.tmpl"
  mica gen micad-config --template "$dir/micad.json.tmpl" --guest /usr/lib/mica/guest/guest.json \
    --vmm-dir /usr/lib/mica/vmm --out "$dir/template.json"
  node_config "$dir" "${upstream[@]}"
  [ "$(jq -r .driver "$dir/config.json")" = "$driver" ] || fail "the configuration at $dir/config.json is not of $driver"
  micad -config "$dir/config.json" >"$dir/micad.log" 2>&1 &
  echo $! >"$dir/micad.pid"
  for _ in $(seq 120); do
    [ -S "$dir/micad.sock" ] && break
    kill -0 "$(cat "$dir/micad.pid")" 2>/dev/null || { cat "$dir/micad.log" >&2; fail "micad ended at its start"; }
    sleep 1
  done
  [ -S "$dir/micad.sock" ] || { cat "$dir/micad.log" >&2; fail "micad made no socket in two minutes"; }
  # One renewal of four hours, longer than the job may run, arms the node's deadline; the build's
  # own VMs are fenced and renewed by mica.
  "$GRPCURL" -plaintext -unix -import-path "$here/../lib/runtimeapi/proto" -proto mica/runtime/v1alpha2/runtime.proto \
    -d '{"length": "14400s", "renewal_number": "1"}' "$dir/micad.sock" mica.runtime.v1alpha2.RuntimeService/RenewDeadline
  echo "release: micad runs $driver at $dir/micad.sock with its deadline armed"
}

node_stop() {
  local dir=$1
  [ -f "$dir/micad.pid" ] || return 0
  kill "$(cat "$dir/micad.pid")" 2>/dev/null || true
  forward_taps -D
}

build() {
  local socket=$1 layouts=$2 id base on=() ids
  read -r -a ids <<<"${IDS:-${all[*]} ${unpublished[*]}}"
  for base in "${bases[@]}"; do on+=(--base "$base"); done
  # The resolve check, a Feature of its own, fails in seconds on each base when a builder VM cannot
  # resolve the names the Features download from, where a Feature would fail minutes later.
  mica plugin build "$here/resolve-check" "${on[@]}" --runtime "$socket" --output "$layouts/resolve-check" \
    --mkfs-erofs "${MKFS_EROFS:-mkfs.erofs}" --option "hosts=${resolved[*]}"
  for id in "${ids[@]}"; do
    [ -f "$here/$id/devcontainer-feature.json" ] || fail "plugins/$id has no Feature"
    # shellcheck disable=SC2086 # each plugin's flags are words
    mica plugin build "$here/$id" "${on[@]}" --runtime "$socket" --output "$layouts/$id" \
      --mkfs-erofs "${MKFS_EROFS:-mkfs.erofs}" ${disk[$id]:+--root-disk-bytes ${disk[$id]}} ${flags[$id]}
  done
}

tags() {
  local prefix=${1%/} id version suffix
  for id in "${all[@]}"; do
    # The Feature's own version is its file's first "version" with a string value.
    version=$(sed -n 's/^ *"version": *"\([^"]*\)".*/\1/p' "$here/$id/devcontainer-feature.json" | head -n 1)
    [ -n "$version" ] || fail "plugins/$id/devcontainer-feature.json has no version"
    for suffix in "${suffixes[@]}"; do echo "$prefix/$id:$version-$suffix"; done
  done
}

push() {
  local layouts=$1 prefix=${2%/} id repository ref digest _ ids
  read -r -a ids <<<"${IDS:-${all[*]}}"
  for id in "${ids[@]}"; do
    repository=$prefix/$id
    if [ -n "${DRY_RUN:-}" ]; then
      mica plugin push "$layouts/$id" "$repository"
      continue
    fi
    # mica prints <repository>:<tag> <digest> <signature> for each plugin it pushed.
    command mica plugin push "$layouts/$id" "$repository" >"$layouts/$id.pushed"
    while read -r ref digest _; do
      [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || fail "mica plugin push printed $ref $digest for $repository"
      echo "$repository@$digest"
    done <"$layouts/$id.pushed"
    [ -s "$layouts/$id.pushed" ] || fail "mica plugin push pushed nothing of $layouts/$id"
  done
}

case ${1:-} in
  node-start) [ $# -eq 2 ] || fail "usage: release.sh node-start <dir>"; node_start "$2" ;;
  node-config) [ $# -ge 3 ] || fail "usage: release.sh node-config <dir> <resolver>..."; node_config "${@:2}" ;;
  node-stop) [ $# -eq 2 ] || fail "usage: release.sh node-stop <dir>"; node_stop "$2" ;;
  build) [ $# -eq 3 ] || fail "usage: release.sh build <socket> <layouts>"; build "$2" "$3" ;;
  tags) [ $# -eq 2 ] || fail "usage: release.sh tags <prefix>"; tags "$2" ;;
  push) [ $# -eq 3 ] || fail "usage: release.sh push <layouts> <prefix>"; push "$2" "$3" ;;
  *) fail "usage: release.sh node-start|node-stop|build|tags|push ..." ;;
esac
