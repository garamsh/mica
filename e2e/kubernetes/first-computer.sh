#!/usr/bin/env bash
# first-computer.sh runs the commands of docs/operations/first-computer.md on this machine, copied out of
# the page in their order, and has Chrome do what the page tells a person to do with the screen. So a
# command the page lacks fails here. Only step 1, which downloads a release, is replaced, by what the
# tree built. The page changes the whole machine and takes nothing back, so this runs only on one that
# is thrown away. It runs as a user who may use sudo.
#
#   first-computer.sh <version> <packages dir> <chart .tgz> <images dir> <k3s dir> <registry dir> <display layout> <browser test>
#   first-computer.sh check
#
# The first six are node.sh's. <display layout> is the plugin display as mica plugin build leaves it, and
# <browser test> the program go test -c -tags computer_real makes of mica/internal/screen. "check" runs
# nothing and holds what the page pins against the files that say it.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
page=$root/docs/operations/first-computer.md

fail() { echo "first-computer.sh: $*" >&2; exit 1; }

# commands prints the nth block of commands of a step, and fails where the step has none.
commands() {
  awk -v step="## $1. " -v nth="$2" '
    /^## / { in_step = index($0, step) == 1 }
    in_step && $0 == "```sh" { n++; in_block = 1; next }
    $0 == "```" { in_block = 0 }
    in_step && in_block && n == nth { print; found = 1 }
    END { exit !found }' "$page" || fail "step $1 of $page has no block of commands $2"
}

if [ "${1:-}" = check ]; then
  version=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["version"])' "$root/plugins/display/devcontainer-feature.json")
  grep -qF "tagged=$version-debian-12-amd64" "$page" || fail "$page does not name the version $version of the plugin display"
  base=$(grep -oE 'docker\.io/library/debian@sha256:[0-9a-f]{64}' "$root/plugins/release.sh")
  grep -qxF "image=$base" "$page" || fail "$page does not make the computer of $base, which the plugins are built on"
  k3s=$(sed -n 's/^K3S_VERSION=//p' "$root/tooling/k3s/fetch.sh")
  grep -qF "INSTALL_K3S_VERSION=$k3s " "$page" || fail "$page does not install k3s $k3s, which the tests run on"
  # What follows runs the blocks by these numbers, so a block that is added has to be run too.
  blocks=$(awk '/^## / { step = substr($2, 1, 1) } $0 == "```sh" { n[step]++ } END { for (i = 1; i <= 8; i++) printf "%d ", n[i] }' "$page")
  [ "$blocks" = "3 2 3 1 1 1 2 1 " ] || fail "$page has $blocks blocks of commands in its steps, and this script runs 3 2 3 1 1 1 2 1"
  echo "first-computer.sh: the page pins display $version, $base and k3s $k3s as the tree does"
  exit 0
fi

[ "$#" -eq 8 ] || fail "usage: $0 <version> <packages dir> <chart .tgz> <images dir> <k3s dir> <registry dir> <display layout> <browser test> | check"
[ "${MICA_DISPOSABLE_MACHINE:-}" = 1 ] ||
  fail "this installs a Kubernetes node on the machine it runs on and takes nothing back; set MICA_DISPOSABLE_MACHINE=1 on one that is thrown away"
version=$1 packages=$2 chart=$3 images=$4 k3s=$5 registry=$6 display=$7 browser=$8
work=$(mktemp -d)
cd "$work"
# What the Sandbox says of its computer, which the logs of the node do not have.
trap '[ "$?" -eq 0 ] || kubectl -n computers get sandbox desktop -o yaml || true' EXIT

# run copies a block into this shell, as a person does, and shows it.
run() {
  commands "$1" "$2" >"$work/block"
  echo "first-computer.sh: step $1, block $2"
  sed 's/^/    /' "$work/block"
  # shellcheck disable=SC1091 # the block is the page's
  . "$work/block"
}

echo "first-computer.sh: step 1, from the tree"
# The registry holds what a release pushes, and its images are pulled from it alone.
sed "s|docker\.io/|registry.test:5443/|" <(commands 1 3) >"$work/pins"
image=$(sed -n 's/^image=//p' "$work/pins")
echo "$image" >"$work/images"
sudo "$here/registry.sh" "$registry" "$work/images"
cp "$packages"/mica_*_amd64.deb "$packages"/mica-node_*_amd64.deb "$chart" .
dpkg-deb --fsys-tarfile mica_*_amd64.deb | tar -xO ./usr/bin/mica >mica
chmod +x mica
plugin=$(./mica plugin push "$display" registry.test:5443/mica/plugins/display | awk '$1 ~ /-debian-12-amd64$/ { print $2 }')
[[ $plugin =~ ^sha256:[0-9a-f]{64}$ ]] || fail "the plugin display of $display was pushed as \"$plugin\""
plugin=registry.test:5443/mica/plugins/display@$plugin
rm mica
# k3s's installer keeps a program that is the version it installs, and k3s takes its own images from here.
sudo install -m 0755 "$k3s/k3s" /usr/local/bin/k3s
sudo install -D -m 0644 "$k3s/k3s-airgap-images-amd64.tar.zst" /var/lib/rancher/k3s/agent/images/k3s-airgap-images-amd64.tar.zst

run 2 1
run 2 2
run 3 1
run 3 2
# No registry holds the images of this commit, and only this machine trusts the tests' registry.
for name in mica-node mica-controller; do
  sudo k3s ctr -n k8s.io images import --index-name "registry.garam.sh/mica/$name:$version" "$images/$name-$version.oci.tar"
done
sudo install -D -m 0644 /usr/local/share/ca-certificates/mica-e2e-registry.crt /var/lib/mica/registry-ca.crt
cat >>values.yaml <<'EOF'
  handlers:
    mica-light: {config: {registry: {ca_file: /var/lib/mica/registry-ca.crt}}}
    mica-computer: {config: {registry: {ca_file: /var/lib/mica/registry-ca.crt}}}
EOF
run 3 3
# The chart has no setting for an authority the node agent trusts when it pulls a plugin.
kubectl -n mica-system set env daemonset/mica-node -c mica-node SSL_CERT_FILE=/var/lib/mica/registry-ca.crt
kubectl -n mica-system rollout status daemonset/mica-node --timeout=300s
run 4 1
run 5 1

# screen runs step 6 until the address it prints is there, has Chrome do <test> with it, and interrupts it.
screen() {
  commands 6 1 >"$work/block"
  sed 's/^/    /' "$work/block"
  # An address left by the screen before would be read for this one's.
  rm -f "$work/address"
  setsid bash -c 'set -eu; . "$1"' step-6 "$work/block" >"$work/address" &
  local shown=$! address=
  for _ in $(seq 60); do
    address=$(grep -oE 'http://127\.0\.0\.1:7700/[^ ]*' "$work/address" 2>/dev/null) && break
    kill -0 "$shown" 2>/dev/null || fail "step 6 ended and showed no address"
    sleep 1
  done
  [ -n "$address" ] || fail "step 6 showed no address in a minute: $(cat "$work/address")"
  SCREEN_ADDRESS=$address SCREEN_PICTURE=$work/picture \
    "$browser" -test.v -test.run "^$1\$" -test.count=1 | tee "$work/browser"
  grep -q "^--- PASS: $1" "$work/browser" || fail "$1 did not pass"
  # A shell starts what it leaves running with interrupts ignored, and the command ends by this alike.
  kill -TERM -- "-$shown"
  wait "$shown" || true
}

export KUBECONFIG
screen TestAPersonClicksAndTypesInTheComputer
run 7 1
run 7 2
screen TestThePersonsPictureIsStillThere
run 8 1
echo "first-computer.sh: the page's commands made a computer whose screen was clicked, typed in, and there again after its sleep"
