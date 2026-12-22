#!/usr/bin/env bash
# node.sh makes this machine a Kubernetes node that runs MICA, by the steps of
# docs/operations/kubernetes-node.md (Debian 13 with k3s) and docs/operations/cluster-install.md, so
# a step those documents lack fails here. It changes the whole machine and takes nothing back, so it
# runs only on one that is thrown away afterwards. It runs as root.
#
#   node.sh <version> <packages dir> <chart .tgz> <images dir> <k3s dir>
#   node.sh logs
#
# <packages dir> is make packages', <chart .tgz> make bundle's, <images dir>
# packaging/bundle/images.sh's and <k3s dir> tooling/k3s/fetch.sh's. "logs" prints what a failed run
# needs to be read.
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
  findmnt -R /mnt/mica-e2e
  losetup -l
  df -h
  journalctl -u k3s --no-pager | grep -i 'mica\|error\|fail' | tail -200
  tail -200 /var/lib/rancher/k3s/agent/containerd/containerd.log
  exit 0
fi

if [ "$#" -ne 5 ]; then
  echo "usage: $0 <version> <packages dir> <chart .tgz> <images dir> <k3s dir> | logs" >&2
  exit 2
fi
version=$1 packages=$2 chart=$3 images=$4 k3s=$5
here=$(cd "$(dirname "$0")" && pwd)

echo "node.sh: k3s"
install -m 0755 "$k3s/k3s" /usr/local/bin/k3s
install -D -m 0644 "$k3s/k3s-airgap-images-amd64.tar.zst" /var/lib/rancher/k3s/agent/images/k3s-airgap-images-amd64.tar.zst
INSTALL_K3S_SKIP_DOWNLOAD=true INSTALL_K3S_SYMLINK=force "$k3s/install.sh" server \
  --write-kubeconfig-mode 0644 --disable traefik,servicelb,metrics-server,local-storage

echo "node.sh: docs/operations/kubernetes-node.md, Debian 13 with k3s"
apt-get install -y "$packages"/mica-node_*.deb
cp /usr/share/mica-node/k3s/config-v3.toml.tmpl /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl
systemctl restart k3s
printf 'tun\nvhost_vsock\nnf_tables\n' >/etc/modules-load.d/mica.conf
modprobe -a tun vhost_vsock nf_tables
node=$(hostname | tr '[:upper:]' '[:lower:]')
timeout 180 sh -c "until kubectl wait --for=condition=Ready node/$node --timeout=60s; do sleep 1; done"
kubectl label node "$node" mica.garam.sh/node=true

echo "node.sh: the state directory, an ext4 with fs-verity"
mkdir -p /var/lib/mica /var/lib/mica-e2e
truncate -s 40G /var/lib/mica-e2e/state.img
mkfs.ext4 -q -O verity /var/lib/mica-e2e/state.img
mount -o loop /var/lib/mica-e2e/state.img /var/lib/mica

echo "node.sh: docs/operations/cluster-install.md"
# The registry holds no image of this commit, so the node is given them under the chart's names.
for name in mica-node mica-controller; do
  k3s ctr -n k8s.io images import --index-name "registry.garam.sh/mica/$name:$version" "$images/$name-$version.oci.tar"
done
helm install mica "$chart" --namespace mica-system --create-namespace --values "$here/values.yaml"
kubectl -n mica-system rollout status daemonset/mica-node --timeout=240s
kubectl -n mica-system wait --for=condition=Available deployment --all --timeout=240s
timeout 120 sh -c "until kubectl wait --for=condition=mica.garam.sh/NodeReady node/$node --timeout=60s; do sleep 1; done"
echo "node.sh: the node $node runs MICA $version"
