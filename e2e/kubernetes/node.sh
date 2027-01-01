#!/usr/bin/env bash
# node.sh makes this machine a Kubernetes node that runs MICA, by the steps of
# docs/operations/kubernetes-node.md (Debian 13 with k3s) and docs/operations/cluster-install.md, so
# a step those documents lack fails here. It changes the whole machine and takes nothing back, so it
# runs only on one that is thrown away afterwards. It runs as root.
#
#   node.sh <version> <packages dir> <chart .tgz> <images dir> <k3s dir> <registry dir> [<gateway values>]
#   node.sh logs
#
# <packages dir> is make packages', <chart .tgz> make bundle's, <images dir>
# packaging/bundle/images.sh's, <k3s dir> tooling/k3s/fetch.sh's and <registry dir> registry.sh's.
# With <gateway values>, a file of chart values that turns the egress gateway on, its address and its
# key are made too (docs/operations/cluster-keys.md). "logs" prints what a failed run needs to be read.
set -euo pipefail

if [ "${MICA_DISPOSABLE_MACHINE:-}" != 1 ]; then
  echo "node.sh: this installs a Kubernetes node on the machine it runs on and takes nothing back; set MICA_DISPOSABLE_MACHINE=1 on one that is thrown away" >&2
  exit 1
fi
export KUBECONFIG=/etc/rancher/k3s/k3s.yaml

if [ "${1:-}" = logs ]; then
  set +e -x
  kubectl get nodes,pods,pvc,pv,sandboxes -A -o wide
  kubectl describe node | tail -80
  kubectl get events -A --sort-by=.lastTimestamp | tail -150
  kubectl -n mica-system describe pods
  for pod in $(kubectl -n mica-system get pods -o name); do
    kubectl -n mica-system logs "$pod" --all-containers --prefix --tail=400
    kubectl -n mica-system logs "$pod" --all-containers --prefix --tail=200 --previous
  done
  kubectl -n mica-gateway describe pods
  kubectl -n mica-gateway logs daemonset/sluice --tail=200
  # micad's report of a VMM that ended, from the whole log, which the tails above may have passed.
  for pod in $(kubectl -n mica-system get pods -o name); do
    kubectl -n mica-system logs "$pod" --all-containers --prefix | grep 'VMM ended\|VMM exited'
  done
  # The files of each Machine that is still on the node.
  find /var/lib/mica -path '*/machines/*' \( -name supervisor.log -o -name firecracker.log -o -name vmm.log \) \
    -print -exec tail -n 40 {} \;
  dmesg -T | grep -v 'veth\|cni0' | tail -600
  free -m
  cat /proc/pressure/memory /proc/pressure/io
  findmnt -R /mnt/mica-e2e
  losetup -l
  df -h
  journalctl -u mica-e2e-registry --no-pager | grep -v ' 200 ' | tail -50
  journalctl -u k3s --no-pager | grep -i 'mica\|error\|fail' | tail -200
  tail -200 /var/lib/rancher/k3s/agent/containerd/containerd.log
  exit 0
fi

if [ "$#" -ne 6 ] && [ "$#" -ne 7 ]; then
  echo "usage: $0 <version> <packages dir> <chart .tgz> <images dir> <k3s dir> <registry dir> [<gateway values>] | logs" >&2
  exit 2
fi
version=$1 packages=$2 chart=$3 images=$4 k3s=$5 registry=$6 gateway=${7:-}
here=$(cd "$(dirname "$0")" && pwd)
node=$(hostname | tr '[:upper:]' '[:lower:]')

# start_k3s starts or restarts k3s and returns once its API answers and the node is Ready, so that
# nothing restarts it while it is still coming up. k3s has panicked while starting, before anything of
# MICA ran, so a k3s that dies is started again, three starts in all, and each death is printed. One
# that stays up without becoming ready is not started again.
start_k3s() {
  local start restarts
  for start in 1 2 3; do
    if systemctl restart k3s; then
      if timeout 180 sh -c "until kubectl get --raw /readyz && kubectl wait --for=condition=Ready node/$node --timeout=10s; do sleep 1; done" >/dev/null 2>&1; then
        restarts=$(systemctl show --property=NRestarts --value k3s)
        [ "$restarts" = 0 ] || echo "node.sh: k3s died while starting and systemd restarted it $restarts time(s)"
        return
      fi
      restarts=$(systemctl show --property=NRestarts --value k3s)
      if [ "$restarts" = 0 ]; then
        echo "node.sh: k3s runs and the node $node is not Ready" >&2
        return 1
      fi
    fi
    echo "node.sh: k3s died while starting (start $start of 3)"
    journalctl -u k3s --no-pager -n 40
  done
  echo "node.sh: k3s did not start" >&2
  return 1
}

echo "node.sh: the registry of the tests' images"
"$here/registry.sh" "$registry"

echo "node.sh: k3s"
install -m 0755 "$k3s/k3s" /usr/local/bin/k3s
install -D -m 0644 "$k3s/k3s-airgap-images-amd64.tar.zst" /var/lib/rancher/k3s/agent/images/k3s-airgap-images-amd64.tar.zst
INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_SKIP_START=true INSTALL_K3S_SYMLINK=force "$k3s/install.sh" server \
  --write-kubeconfig-mode 0644 --disable traefik,servicelb,metrics-server,local-storage
start_k3s

echo "node.sh: docs/operations/kubernetes-node.md, Debian 13 with k3s"
apt-get install -y "$packages"/mica-node_*.deb
cp /usr/share/mica-node/k3s/config-v3.toml.tmpl /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl
start_k3s
printf 'tun\nvhost_vsock\nnf_tables\n' >/etc/modules-load.d/mica.conf
modprobe -a tun vhost_vsock nf_tables
kubectl label node "$node" mica.garam.sh/node=true

echo "node.sh: the state directory, an ext4 with fs-verity"
mkdir -p /var/lib/mica /var/lib/mica-e2e
truncate -s 40G /var/lib/mica-e2e/state.img
mkfs.ext4 -q -O verity /var/lib/mica-e2e/state.img
# Direct I/O: a buffered loop device caches what a suspend writes a second time, unthrottled, in the
# Pod's memory limit, and the kernel then kills the VM (issue 1416).
dev="$(losetup --find --show --direct-io=on /var/lib/mica-e2e/state.img)"
# The kernel can drop direct I/O without an error.
[ "$(losetup --noheadings --output DIO "$dev" | tr -d ' ')" = 1 ]
mount "$dev" /var/lib/mica
# micad trusts the tests' registry by the file values.yaml names, in the state directory its Pod has.
cp /usr/local/share/ca-certificates/mica-e2e-registry.crt /var/lib/mica/registry-ca.crt

echo "node.sh: docs/operations/cluster-install.md"
# The registry holds no image of this commit, so the node is given them under the chart's names.
for name in mica-node mica-controller; do
  k3s ctr -n k8s.io images import --index-name "registry.garam.sh/mica/$name:$version" "$images/$name-$version.oci.tar"
done
if [ -n "$gateway" ]; then
  ip address add 10.77.255.1/32 dev lo
fi
helm install mica "$chart" --namespace mica-system --create-namespace --values "$here/values.yaml" ${gateway:+--values "$gateway"}
if [ -n "$gateway" ]; then
  openssl genpkey -algorithm X25519 |
    kubectl -n mica-gateway create secret generic sluice-keys --from-file=gateway.pem=/dev/stdin
fi
kubectl -n mica-system rollout status daemonset/mica-node --timeout=240s
kubectl -n mica-system wait --for=condition=Available deployment --all --timeout=240s
timeout 120 sh -c "until kubectl wait --for=condition=mica.garam.sh/NodeReady node/$node --timeout=60s; do sleep 1; done"
echo "node.sh: the node $node runs MICA $version"

# The tests' images are pulled into containerd under the name the tests give them, and into micad's
# cache by a Pod of mica-light, from the registry here, each under a second repository.
fetch() {
  local ref=$1
  local from=${ref/\/library\//\/source\/}
  k3s ctr -n k8s.io images pull "$from" >/dev/null
  kubectl run fetch --image="$from" --restart=Never \
    --overrides='{"spec":{"runtimeClassName":"mica-light","automountServiceAccountToken":false}}' --command -- true
  if ! kubectl wait --for=jsonpath='{.status.phase}'=Succeeded pod/fetch --timeout=120s; then
    kubectl describe pod fetch
    return 1
  fi
  kubectl delete pod fetch
  k3s ctr -n k8s.io images tag --force "$from" "$ref"
  timeout 60 sh -c "until k3s crictl inspecti -q $ref >/dev/null 2>&1; do sleep 1; done"
}
refs=$(grep -oE 'registry\.test:5443/library/[a-z]+@sha256:[0-9a-f]{64}' "$here/cluster_test.go")
for ref in $refs; do
  fetch "$ref"
done
