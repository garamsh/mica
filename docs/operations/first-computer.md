# A first computer with a screen

From one bare machine to a computer with a screen that you click and type in, on a Kubernetes cluster of that one machine. Every step is here; the other operations documents say what each part can do besides and are named where they go on.

`make test-first-computer` copies the commands below, in their order, on a clean Ubuntu 24.04 machine in every full CI run (`e2e/kubernetes/first-computer.sh`). It replaces step 1, which downloads a release, by what the tree builds, and has the cluster trust the registry that serves it.

## What the machine needs

- An x86_64 machine with Ubuntu 24.04 or Debian 13, and nothing of Kubernetes on it. The steps change the whole machine, so take one you can install anew.
- `/dev/kvm`: `ls /dev/kvm` shows it. A virtual machine has it where its host gives it nested virtualization.
- 4 processors, 8 GiB of memory and 20 GiB free under `/var/lib`.
- A user who may use `sudo`, and `curl`, `gpg`, `openssl` and Helm 3 or later.

Run all steps in one shell and in one empty directory, since later steps use the variables and the files of earlier ones.

## 1. Fetch a release

Set `tag` to the release: the newest `version` that `https://dl.garam.sh/mica/index.json` lists. It has to be v0.5.0 or one of its pre-releases, or later.

```sh
tag=<tag>
base=https://dl.garam.sh/mica/$tag
curl -fsSLO "$base/SHA256SUMS" -O "$base/SHA256SUMS.asc" -O "$base/mica.asc"
gpg --show-keys --with-fingerprint mica.asc
```

Compare the fingerprint it prints with the one garam.sh publishes, and stop where they differ ([install.md](./install.md) §Install the packages). Then fetch the two packages and the chart, and check them:

```sh
gpg --import mica.asc
gpg --verify SHA256SUMS.asc SHA256SUMS
grep -oE '(mica|mica-node)_[^ ]*_amd64\.deb$|mica-chart-[^ ]*\.tgz$' SHA256SUMS | while read -r file; do curl -fsSLO "$base/$file"; done
sha256sum --check --ignore-missing SHA256SUMS
```

The plugin that gives a computer its screen, and the image the computer is made of, are named by their digests. The plugin is built for the image's distribution, here Debian 12:

```sh
display=mica/plugins/display tagged=1.0.5-debian-12-amd64
digest=$(curl -fsSI -H 'Accept: application/vnd.oci.image.manifest.v1+json' "https://registry.garam.sh/v2/$display/manifests/$tagged" | tr -d '\r' | sed -n 's/^docker-content-digest: //Ip')
plugin=registry.garam.sh/$display@$digest
image=docker.io/library/debian@sha256:b67460dbc208490b4a9bc304fbf64bdbba683ac535343686e2fe5639eeffd9e6
```

## 2. Make the machine a Kubernetes node

The package `mica-node` holds the runtime that Kubernetes starts a computer with, and `mica` the command that shows its screen. k3s reads the template when it starts, so it comes first:

```sh
sudo apt-get install -y ./mica_*_amd64.deb ./mica-node_*_amd64.deb
sudo mkdir -p /var/lib/rancher/k3s/agent/etc/containerd
sudo cp /usr/share/mica-node/k3s/config-v3.toml.tmpl /var/lib/rancher/k3s/agent/etc/containerd/
printf 'tun\nvhost_vsock\nnf_tables\n' | sudo tee /etc/modules-load.d/mica.conf
sudo modprobe -a tun vhost_vsock nf_tables
```

Install k3s, and give your user its key to the cluster:

```sh
curl -fsSL --retry 5 https://get.k3s.io | sudo INSTALL_K3S_VERSION=v1.36.8+k3s1 sh -s - server --disable traefik,servicelb,metrics-server
export KUBECONFIG=$PWD/kubeconfig
(umask 077 && sudo cat /etc/rancher/k3s/k3s.yaml >"$KUBECONFIG")
until kubectl get nodes -o name | grep -q .; do sleep 1; done
node=$(kubectl get nodes -o jsonpath='{.items[0].metadata.name}')
kubectl wait --for=condition=Ready "node/$node" --timeout=180s
kubectl label node "$node" mica.garam.sh/node=true
```

[kubernetes-node.md](./kubernetes-node.md) says what a node needs, and has the steps for Talos and kubeadm.

## 3. Install MICA with devices and sessions on

A computer's screen is used over the node API, which serves TLS. Make it a certificate for the node's address:

```sh
address=$(kubectl get node "$node" -o jsonpath='{.status.addresses[?(@.type=="InternalIP")].address}')
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -days 365 \
  -subj "/CN=$node" -addext "subjectAltName=IP:$address" -keyout node-api.key -out node-api.crt
kubectl create namespace mica-system
kubectl -n mica-system create secret tls mica-node-api --cert=node-api.crt --key=node-api.key
```

Devices and sessions are off unless the values turn them on. `digest-at-pull` lets the image cache be on any file system, and the last three values are k3s's paths:

```sh
cat >values.yaml <<'EOF'
node:
  devices:
    enabled: true
    sharedMemoryBytes: 536870912
  nodeAPI:
    tlsSecretName: mica-node-api
    sessions:
      enabled: true
  imageStore:
    integrity: digest-at-pull
  kubelet:
    kubeconfig: /var/lib/rancher/k3s/agent/kubelet.kubeconfig
    pkiDir: /var/lib/rancher/k3s/agent
  containerdRunDir: /run/k3s/containerd
EOF
```

```sh
helm install mica ./mica-chart-*.tgz --namespace mica-system --values values.yaml
kubectl -n mica-system rollout status daemonset/mica-node --timeout=300s
kubectl -n mica-system wait --for=condition=Available deployment --all --timeout=300s
kubectl wait --for=condition=mica.garam.sh/NodeReady "node/$node" --timeout=300s
```

[cluster-install.md](./cluster-install.md) has every value, and [computer-sessions.md](./computer-sessions.md) what sessions are.

## 4. Make the computer

A computer is a `Sandbox`. Its annotation lists its plugins, and each of a plugin's devices that it turns on. The `display` plugin brings the screen, the pointer and the keyboard, and one that `devices` does not name stays off:

```sh
kubectl create namespace computers
kubectl apply -f - <<EOF
apiVersion: agents.x-k8s.io/v1beta1
kind: Sandbox
metadata:
  name: desktop
  namespace: computers
  annotations:
    sandbox.garam.sh/plugins: >-
      [{"name": "display", "ref": "$plugin",
        "devices": {"monitor/v1alpha1": {}, "pointer/v1alpha1": {}, "keyboard/v1alpha1": {}}}]
spec:
  operatingMode: Running
  podTemplate:
    spec:
      runtimeClassName: mica-light
      automountServiceAccountToken: false
      containers:
        - name: computer
          image: $image
          command: [sleep, infinity]
          resources:
            limits: {cpu: "2", memory: 1Gi}
EOF
kubectl -n computers wait --for=condition=sandbox.garam.sh/Plugins sandbox/desktop --timeout=300s
```

`mica-light` runs it on Firecracker, and `mica-computer` on Cloud Hypervisor.

## 5. Give yourself the right to use it

Nobody may use a computer at first. Bind the role of a person to an account, in this namespace alone, and take a token of the account for an hour:

```sh
kubectl -n computers create serviceaccount me
kubectl -n computers create rolebinding me --clusterrole=sandbox-sessions-person --serviceaccount=computers:me
(umask 077 && kubectl -n computers create token me --audience=sandbox-node-api --duration=1h >token)
```

An agent's program gets `sandbox-sessions-agent` instead, never the role of a person ([computer-sessions.md](./computer-sessions.md) §The rights).

## 6. See the screen, click and type

```sh
endpoint=$(kubectl -n computers get sandbox desktop -o jsonpath='{.metadata.annotations.sandbox\.garam\.sh/node-endpoint}')
mica computer screen --url "$endpoint/v1/namespaces/computers/sandboxes/desktop" \
  --ca-file node-api.crt --token-file token --listen 127.0.0.1:7700
```

It prints an address and serves it until you interrupt it. Open the address in Chrome on this machine. From another machine, first run `ssh -L 7700:127.0.0.1:7700 <this machine>` there, and open the same address.

The screen is an empty desktop. Click it with the right button, and a menu opens; the arrow keys move in it, and Escape closes it. A program of your image, started in the computer with `DISPLAY=:1` in its environment, opens its window here.

## 7. Let it sleep, and wake it

Suspended, the computer is kept on the node's disk with its memory, and uses no processor and no memory. Interrupt the command of step 6, then:

```sh
kubectl -n computers patch sandbox desktop --type=merge -p '{"spec": {"operatingMode": "Suspended"}}'
kubectl -n computers wait --for=delete pod/desktop --timeout=300s
```

Wake it, and it goes on where it was, with an open menu still open. It is awake once it is ready, and its screen, pointer and keyboard are up again a few seconds later, which the second wait is for. Then run the command of step 6 again to see it:

```sh
kubectl -n computers patch sandbox desktop --type=merge -p '{"spec": {"operatingMode": "Running"}}'
kubectl -n computers wait --for=condition=Ready sandbox/desktop --timeout=300s
kubectl -n computers wait --for=condition=sandbox.garam.sh/Plugins sandbox/desktop --timeout=300s
```

## 8. Remove it

```sh
kubectl delete namespace computers
```

The computer and its disk are gone, and the cluster is ready for another. To take MICA off the machine, go on with [cluster-install.md](./cluster-install.md) §Uninstall.
