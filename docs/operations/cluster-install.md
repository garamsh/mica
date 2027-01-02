# Installing MICA on a Kubernetes cluster

How the operator installs MICA's install bundle on a cluster they run: the release's bundle and its checks, what the cluster needs first, the Secrets the operator makes, the chart's values, the signing policy, connecting the cluster to garam, and the plain manifests for an operator without Helm ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 2 to 5). The cluster and its nodes are the operator's; this document says what MICA needs of them. The keys of models and APIs are [cluster-keys.md](./cluster-keys.md), and upgrades are [cluster-upgrade.md](./cluster-upgrade.md).

Checked by reading `deploy/helm/mica/`, `.github/workflows/release.yml` and `lib/workspaceapi/`, and by `make test-controller`, which lints the chart, renders it under the default values, the test cluster's (`ci/test-cluster-values.yaml`) and every option on, and creates every rendered object on an envtest API server of Kubernetes 1.36. `make test-kubernetes` installs the chart's `.tgz` of the tree with `helm install` on one k3s node (`e2e/kubernetes/node.sh`), with the egress gateway's own address and key and its sockets for containers on, and runs Sandboxes and Pods on it that reach the gateway. The other steps were not run on a cluster, and none against a published release: every release so far is a pre-release from before the install bundle joined the release.

## Contents
- The release's bundle
- Before the install
- Volumes
- The Secrets the operator makes
- Values
- Install
- Pod Security
- The signing policy
- Plugins in your own registry
- Connecting the cluster to garam
- Moving from EgressRoute to ModelProvider
- Turning on internet egress
- Reaching a node's API
- What the gateway holds open
- Plain manifests
- Uninstall

## The release's bundle

Each release carries the install bundle at the tag's one version ([ADR 0178](../architecture/adr/0178-the-release-carries-the-install-bundle-at-the-tags-one-version-the-chart-the-manifests-and-the-talos-extension-as-assets-and-the-chart-and-two-images-signed-in-the-registry-amending-adr-0095-item-2.md), and the Talos extension's image of [ADR 0190](../architecture/adr/0190-the-release-pushes-the-talos-extension-to-prefix-slash-talos-slash-mica-shim-signs-it-by-digest-and-lists-it-in-the-index-amending-adr-0178.md)). Values in angle brackets are yours: `<tag>` is the release tag, such as `v0.2.0`.

| Part | Where | What it is |
|---|---|---|
| `mica-chart-<tag>.tgz` | the release store, `https://dl.garam.sh/mica/<tag>/`, and as the OCI chart `oci://registry.garam.sh/mica/charts/mica`, version `<tag>` without its `v` | the Helm chart `mica`, whose `appVersion` is the tag and whose images' tag is the appVersion |
| `mica-manifests-<tag>.yaml` | the release store | the same objects rendered as plain manifests (§Plain manifests) |
| `mica-shim-talos-extension-<tag>-linux-amd64.oci.tar` | the release store, and as the image `registry.garam.sh/mica/talos/mica-shim:<tag>` | the Talos system extension `mica-shim`, an OCI image layout tar, and the same image in the registry, which an installer or an image factory names ([kubernetes-node.md](./kubernetes-node.md) §Talos) |
| `registry.garam.sh/mica/mica-node:<tag>`, `registry.garam.sh/mica/mica-controller:<tag>` | the registry | the node agent's image, with micad, the supervisor and the VMMs at their packaged paths, and `mica-controller`'s |
| the `mica-node` package | the release's apt and dnf repositories, `https://dl.garam.sh/mica/apt/`, for a release that is not a pre-release | the shim and its runtime handlers for a node that is not Talos ([kubernetes-node.md](./kubernetes-node.md) §Debian 13 with kubeadm) |
| the `mica` package | the release store and the same repositories | the operator's command, which `cluster-upgrade.md` uses; it needs no access to a node |

`https://dl.garam.sh/mica/index.json` lists the releases; a release's entry names each file with its `sha256`, and under `images` the reference and digest of each image, the chart and the Talos extension. Check what you install against what the release workflow signed:

1. The files: `SHA256SUMS` with its cosign bundle, then each file against it, as [install.md](./install.md) §Install the packages does for the packages:

   ```
   cosign verify-blob --bundle SHA256SUMS.sigstore.json \
     --certificate-identity 'https://github.com/garamsh/mica/.github/workflows/release.yml@refs/tags/<tag>' \
     --certificate-oidc-issuer https://token.actions.githubusercontent.com SHA256SUMS
   sha256sum --check --ignore-missing SHA256SUMS
   ```

2. The two images, the chart and the Talos extension. Each is signed by its digest in the registry, with the same identity. The tag's entry in the index lists them under `images` as `mica-node`, `mica-controller`, `mica-chart` and `mica-shim-talos-extension`, each with its reference and digest; check each by that digest:

   ```
   curl -fsS https://dl.garam.sh/mica/index.json \
     | jq -r --arg tag '<tag>' '.releases[] | select(.version == $tag) | .images[] | "\(.reference | sub(":[^:/]*$"; ""))@\(.digest)"' \
     | while read -r ref; do
         cosign verify \
           --certificate-identity 'https://github.com/garamsh/mica/.github/workflows/release.yml@refs/tags/<tag>' \
           --certificate-oidc-issuer https://token.actions.githubusercontent.com "$ref" >/dev/null \
           && echo "verified $ref" || echo "NOT VERIFIED $ref"
       done
   ```

   The references checked are `registry.garam.sh/mica/mica-node@<digest>`, `registry.garam.sh/mica/mica-controller@<digest>`, `registry.garam.sh/mica/charts/mica@<digest>` and `registry.garam.sh/mica/talos/mica-shim@<digest>`. The release workflow runs the same check on each before it ends (`.github/workflows/release.yml`, "Check the signatures").

To have the cluster itself refuse an unsigned image, name that identity in the signing policy (§The signing policy).

## Before the install

| Need | What meets it |
|---|---|
| Kubernetes 1.35 or later | in-place Pod resize is GA there; the chart refuses an older cluster by name |
| Each workspace node prepared and labelled | [kubernetes-node.md](./kubernetes-node.md): the requirements, the shim and its runtime handlers, the label `mica.garam.sh/node=true` (the value `nodeSelector`) |
| The state directory on each node | the value `node.stateDir`, an ext4 with fs-verity for the image cache, or any file system with `node.imageStore.integrity: digest-at-pull` ([ADR 0171](../architecture/adr/0171-an-operator-may-choose-an-image-cache-checked-by-a-digest-taken-at-pull-on-a-node-whose-kernel-has-no-fs-verity-amending-adr-0008.md)). A state directory on a loop device needs the device in direct I/O (`losetup --direct-io=on`; the kernel can drop it without an error, so check that `losetup -l` shows DIO 1): buffered, what a suspend writes is cached twice within the Pod's memory limit, and the kernel kills the VM |
| cert-manager, only with `controller.webhook.certManager.enabled` | an issuer the value `controller.webhook.certManager.issuerRef` names, or none, and the chart makes a self-signed one |

At install and upgrade the chart reads each selected node: one whose kubelet reports runtime handlers without `mica-light` and `mica-computer` refuses the install, naming the node. `helm template` and a dry run read no node.

## Volumes

Which of a Pod's volumes a MICA VM holds, checked by reading `podVolumes` in `host/internal/node/podlayout.go` and by its tests ([ADR 0220](../architecture/adr/0220-a-pod-that-mounts-a-volume-a-mica-vm-does-not-carry-does-not-start-amending-adr-0193-item-7.md), [ADR 0221](../architecture/adr/0221-a-claim-reaches-a-vm-as-one-disk-image-file-in-the-claims-filesystem-attached-at-boot-under-a-lock-with-a-generation-a-snapshot-must-match-amending-adr-0193-item-7-and-adr-0187.md)).

| Volume | In the VM |
|---|---|
| `emptyDir`, on disk or with `medium: Memory` | yes |
| `image`, its reference pinned by a sha256 digest | yes, read-only |
| The service account token volume Kubernetes adds by itself (`kube-api-access-*`) | no: the Pod starts, and `/var/run/secrets/kubernetes.io/serviceaccount` holds no token |
| `persistentVolumeClaim`, of volumeMode `Filesystem` and `ReadWriteOnce` or `ReadWriteOncePod` | yes, in a disk of its own that outlives the Pod ([persistent-volumes.md](./persistent-volumes.md)) |
| Every other kind, `configMap`, `secret`, `projected` and `downwardAPI` among them | no: a Pod that mounts one does not start, and its events name the volume and the kind |

- A volume no container mounts refuses nothing.
- To keep the token volume off a Pod, set `automountServiceAccountToken: false` in the Pod's spec or on its ServiceAccount.

## The Secrets the operator makes

The chart makes no Secret holding a value of the operator's, and an install needs none to start: each is made for the value that names it.

| Secret | Namespace | What it holds |
|---|---|---|
| `gateway.keySecretName`, empty by default | `gateway.namespace` (`mica-gateway`) | the gateway's X25519 private key, where the operator keeps it rather than each gateway making its own: [cluster-keys.md](./cluster-keys.md) §The gateway's key |
| each `ModelProvider`'s `secretRef` | `gateway.namespace` | a model API's key: [cluster-keys.md](./cluster-keys.md) §Registering a model API |
| `node.nodeAPI.tlsSecretName` | the release's | the node API's serving pair (`kubernetes.io/tls`) from the operator's CA |
| `gateway.events.tokenSecretName` | `gateway.namespace` | the bearer token, key `token`, sent to the CloudEvents sink |

The gateway's namespace is made by the chart; a Secret in it is made after the namespace exists, before the gateway needs it.

## Values

`deploy/helm/mica/values.yaml` names every value and what it does. The ones an install usually sets:

| Value | Purpose |
|---|---|
| `nodeSelector`, `tolerations` | the nodes micad runs on, and a taint the operator keeps them for workspaces with |
| `node.wakePortRange` | the node ports, `first-last`, a Pod's `sandbox.garam.sh/wake-ports` chooses from, `30000-32767` by default |
| `node.stateDir`, `node.imageStore` | the state directory on the node, mounted at the same path in the Pod, and the image cache's integrity mode |
| `node.registryMirrors` | the mirrors each handler's micad asks for an image before its registry, by registry host, such as `{"registry.example.com": ["http://mirror.example.svc:5000"]}`; each is `http://host[:port]` or `https://host[:port]`, tried in order, with the registry as the `ns` query containerd sends. The registry still says whether a pull may read the image and whether its repository holds each blob, and serves what no mirror does. A mirror gets no Pod's pull secret, and an `http://` one no credential at all. An HTTPS mirror with a private authority needs it in the handler's `registry.ca_file` |
| `node.containerdContentDir`, `node.containerdContentRegistries` | containerd's content store on each node, such as `/var/lib/containerd/io.containerd.content.v1.content`, mounted read-only into each handler's micad, and the registry hosts whose images' layers are read from it: micad reads a layer containerd holds after the image's registry says its repository holds it. With either empty, the default, none is read. A listed registry's answer is trusted, so list none that someone who may create Pods controls. The directory must exist on every node the DaemonSet runs on, or its Pod does not start. Where containerd's CRI setting `discard_unpacked_layers` is on, Talos's default, it keeps no layer and these values gain nothing: set it to `false` on each node, on Talos in `/etc/cri/conf.d/20-customization.part` |
| `node.handlers.<handler>.config` | each handler's micad configuration over the chart's defaults: the defaults name the image's VMM, kernel and initrds, whose paths and digests the handler's init container reads from the image's `guest.json` and `vmm.json` at each start of the Pod, so a value here only overrides; `vmm_uid_range` and `network` are each handler's own |
| `node.devices.enabled`, `node.devices.sharedMemoryBytes` | let a Sandbox's list of plugins turn on the devices a plugin has drivers of, such as a screen ([device-driver.md](../architecture/device-driver.md)), off by default. `sharedMemoryBytes` is the most memory the VMs of one handler share with the node for them, and the memory the handler reports for the node is less by it. To turn devices off, set `enabled` to `false` and leave `sharedMemoryBytes` until no VM has shared memory: without it micad does not start while one has, and names it |
| `node.devices.memoryLimit`, `node.devices.users` | the most shared memory the devices of one VM take (`64Mi`), and the user numbers of the processes that read what the VMs' drivers send, which nothing else on the node runs as; `users.count` is the most VMs with devices on at once |
| `node.devices.readersMemoryLimit` | the most memory those processes have together on a node, `4Gi` by default. It is used outside every Pod, so neither a Pod's request nor what the node has to allocate counts it: keep as much free, such as with the kubelet's `system-reserved`. The process of one VM may take 1536 MiB with a `memoryLimit` of `64Mi`, and a screen of 1920x1080 that one client watches takes 32 MiB of it in pictures. So the default has room for the pictures of about a hundred such screens, or for two processes at their own limit. A node with hundreds of VMs that have devices on needs a higher value, whatever `users.count` allows. The lowest is what one process may take, 1536 MiB with a `memoryLimit` of `64Mi`: `mica-node` does not start below it. Above the limit the kernel ends one of the processes, which may be another VM's than the one that took the most, and that VM's devices are opened again |
| `node.nodeAPI` | the node API's serving pair, authentication, authorization (an AuthZEN decision server in `authorization.authzen.url`, optional), preview URL template and `sessions`, off by default ([computer-sessions.md](./computer-sessions.md)) |
| `gateway.listenAddress` (`10.77.255.1`) | the address on each node the gateway listens on, which the node agent gives the gateway's table and each handler's micad sends its workspaces to, at the ports of `gateway.transparent`. micad puts it on the node's loopback interface unless another interface has it ([ADR 0260](../architecture/adr/0260-the-chart-always-installs-the-egress-gateway-which-makes-a-key-of-its-own-in-memory-where-the-operator-names-none-and-micad-holds-its-address-on-the-node-amending-adr-0120-item-2-and-adr-0173-item-1.md)). Name another where the nodes have to reach that address elsewhere, outside each handler's `network.ipv4_prefix` |
| `node.egressForbidden` | the installation's own ranges, such as its service, Pod and node networks, as CIDRs; no workspace reaches into one, and without any no workspace reaches the internet |
| `node.egressInternal` | the destinations inside those ranges a workspace may reach, each `name:port` or `address:port`; its `EgressPolicy`'s `hosts` must name one too, a name without a port standing for 443 |
| `gateway.destinationCAs` | the certificate authorities the gateway trusts for a destination beside the public ones, each `hosts`, `configMap` and `key` (§Reaching a node's API) |
| `gateway.transparent.tcpPort` (3181) | the gateway's listener for a workspace's TCP to other ports than 80, 443 and 53. It is not turned off: the gateway is a workspace's only way out ([ADR 0262](../architecture/adr/0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)), so the chart refuses 0 here and a `gateway.image.tag` it cannot read as `v0.1.0-dev.8` or later ([ADR 0231](../architecture/adr/0231-a-workspace-reaches-the-internet-and-its-app-connections-through-the-gateway-which-takes-its-other-tcp-amending-adr-0173-items-2-3-and-6.md)) |
| `gateway.maxConnections`, `gateway.idleTimeout`, `gateway.maxLLMBodiesMiB` | the connections one workspace may hold at the gateway at once (1024), how long a silent one is kept (2h4m), and the MiB of model requests' bodies the gateway holds for one workspace at once (128); §What the gateway holds open |
| `gateway.containerSockets.enabled` | give a container of a Pod that is no VM a socket of the gateway, off by default; it needs a gateway that runs as user 0 (§The gateway's socket in a container) |
| `gateway.containerSockets.registrar.image` | Kubernetes' `csi-node-driver-registrar`, which names the driver to the kubelet; pinned by digest |
| `gateway.podSecurity`, `podSecurity` | the Pod Security Admission labels `enforce`, `audit` and `warn` of the gateway's namespace and of the release's namespace (§Pod Security), each `privileged` by default; a mode set to `""` puts no label |
| `gateway.events.sink` | the CloudEvents sink of the gateway's usage and limits, an `http` or `https` URL; one per gateway |
| `gateway.events.tokenSecretName`, `gateway.events.audience` | the bearer token sent with the events, from a Secret (§The Secrets the operator makes first) or a projected token of the ServiceAccount `sluice` of `gateway.namespace` for that audience, which the kubelet refreshes; one of the two, or neither |
| `gateway.events.ca.configMap`, `gateway.events.ca.key` (`ca.crt`) | a ConfigMap in `gateway.namespace` holding the PEM roots an `https` sink's certificate chains to, mounted on the gateway as `--events-ca-file`; empty, the gateway trusts the host's roots |
| `tokenBroker.address`, `tokenBroker.audience` | the app token broker the operator's caller runs, and the audience of the gateway's ServiceAccount token for it ([ADR 0174](../architecture/adr/0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) item 8); empty, no broker is set |
| `tokenBroker.ca.configMap`, `tokenBroker.ca.key` (`ca.crt`) | a ConfigMap in `gateway.namespace` holding the PEM roots a `dns:///` broker's certificate chains to, mounted on the gateway as `--token-broker-ca-file`; empty, the gateway trusts the host's roots (§The token broker's CA) |
| `tokenBroker.clientCertificate.secret`, `.certKey` (`tls.crt`), `.keyKey` (`tls.key`) | a Secret in `gateway.namespace` holding the PEM certificate and key the gateway shows a `dns:///` broker, such as the cluster's X.509-SVID, mounted as `--token-broker-cert-file` and `--token-broker-key-file`; sluice reads them again at each new connection; empty, the gateway shows none and the projected ServiceAccount token alone authenticates it |

### Callers outside the cluster

With `node.prepareImages` set, a client that changes a Sandbox's image calls `POST .../sandboxes/<name>/prepare` with `{"image": "<repository>@<digest>"}` until the answer's `state` is `Ready`, and then deletes the Pod or suspends the Sandbox, so that neither the kubelet nor micad fetches the image while the workspace is down. The chart then gives `mica-node` containerd's socket, `node.containerdRunDir`'s `containerd.sock`, and the caller needs `create` on `sandboxes/prepare`, or the AuthZEN action `sandbox.prepare`. It is off by default because the kubelet takes an image it did not fetch itself as one the node always had: another Pod of the node, of another RuntimeClass, can run a private image prepared this way without credentials of its own. On nodes that run more than one tenant's Pods, set the kubelet's `imagePullCredentialsVerificationPolicy` to `AlwaysVerify`, which has it check every image's credentials.

`node.nodeAPI.authentication` and `node.nodeAPI.authorization` are written as they are into the `nodeAPI` section of `mica-node`'s configuration file ([ADR 0125](../architecture/adr/0125-the-node-api-authenticates-a-caller-by-oidc-jwt-or-mutual-tls-and-authorizes-it-by-openid-authzen-or-by-kubernetes-rbac-when-no-decision-server-is-set-superseding-adr-0120-item-3-and-adr-0121.md) item 10), so the keys are the file's, and a key it does not know fails the node agent at start. By default the node API accepts the ServiceAccount tokens of programs in the cluster. A caller outside the cluster presents an OIDC token of an issuer you list, or a client certificate of a CA or SPIFFE trust domain you list; each listed source is accepted beside the ServiceAccount tokens unless `serviceAccount.enabled` is `false`.

```yaml
node:
  nodeAPI:
    tlsSecretName: mica-node-api-tls
    authentication:
      jwt:
        - issuer:
            url: https://idp.example.com        # https only; its discovery document is read from here
            audiences: [sandbox-node-api]
          claimMappings:
            username: {claim: sub, prefix: "idp:"}      # a prefix is required, if only ""
            groups: {claim: groups, prefix: "idp:"}     # optional
      x509:
        - name: operators
          certificateAuthority: /host/etc/mica-node/client-ca.pem
          username: {from: commonName, prefix: "x509:"}   # commonName, dnsName or uri
```

- **A file the section names is read inside the `mica-node` Pod.** The Pod mounts the serving Secret at `/etc/mica-node/tls`, the configuration at `/etc/mica-node/config` and the node's root read-only at `/host`, and nothing else. A file you put on each node, such as `/etc/mica-node/client-ca.pem` above, is at `/host/etc/mica-node/client-ca.pem` in the Pod. This holds for `x509[].certificateAuthority`, `jwt[].issuer.certificateAuthority` (an issuer whose certificate a public CA signed needs none), `spiffe[].bundleFile` and `workloadAPISocket`, and the `authzen.client` files. The node agent reads an `x509` CA file and a SPIFFE `bundleFile` again when it changes, and keeps the last that parsed; the others it reads at start.
- **A listed source cannot speak as a Kubernetes identity.** A token of an issuer you list, or a certificate of an `x509` CA you list, is refused when its name or one of its groups, after the prefix, begins `system:`, so a prefix such as `idp:` is what makes a name safe.
- **Without a decision server, RBAC grants the caller.** Each call is a SubjectAccessReview of the caller's name and groups on the `sandboxes` of `agents.x-k8s.io`, by the subresource of its action (`wake`, `pause`, `restart`, `exec`, `terminal`, `files`, `ports`, `proxy`; those of sessions are in [computer-sessions.md](./computer-sessions.md) §The rights). Bind a Role or ClusterRole to `idp:alice` or to a group `idp:ops` as to any user. A decision is kept for `authorization.cache.allowTTL` and `denyTTL` (5 seconds by default, at most 60), by the caller's name, groups and attributes, so a change to a group is in effect when the TTL ends.
- **A token of an issuer lasts no longer than `maxTokenLifetime`** (an hour by default): a token whose `exp` is further from its `iat` is refused.

### The token broker's CA

A broker reached at `dns:///` is verified against the roots in `--token-broker-ca-file`. A broker that signs its own serving certificate, as garam's connector does, is trusted only through `tokenBroker.ca`. Kubernetes mounts a ConfigMap of the Pod's own namespace alone, so the ConfigMap must be in `gateway.namespace` (`mica-gateway`). With a `dns:///` address and no CA, the chart still installs, and warns in the rendered manifest and in the notes `helm install` prints.

When the broker is garam's connector, its chart writes the ConfigMap `<release>-token-broker` with key `ca.crt` into each namespace of its `connector.tokenBroker.caNamespaces`, and keeps it in step with its serving certificates (garamsh/garam#3131). Set that value to `[mica-gateway]`: its default was written as the namespace of v0.1.x, `mvmd-gateway`. Install MICA first, so the namespace exists. For a garam release `garam` in `garam-system`, the connector's `<release>-token-broker` holds these values:

```yaml
tokenBroker:
  address: dns:///garam-connector.garam-system.svc:8443   # its token-broker key
  audience: garam-token-broker                            # its audience key
  ca:
    configMap: garam-token-broker
    key: ca.crt
```

For any other broker, put its CA into `gateway.namespace` yourself and name it, for example by copying it:

```
kubectl -n <broker-namespace> get configmap <broker-ca> -o jsonpath='{.data.ca\.crt}' > broker-ca.crt
kubectl -n mica-gateway create configmap broker-ca --from-file=ca.crt=broker-ca.crt
```

and setting `tokenBroker.ca.configMap: broker-ca`, or have a tool such as trust-manager keep it there. A copy made by hand does not follow the broker's certificate when it is replaced. garam's connector issues a new certificate each time it starts and replaces it every 60 days. sluice v0.1.0-dev.8, which this chart's `gateway.image.tag` names and `host/go.mod` pins, reads the CA file again at each new connection to the broker and keeps the connections open (garamsh/sluice#23, #25), so the gateway follows the ConfigMap with no restart. sluice v0.1.0-dev.3 and earlier read the file once, at start: a cluster that sets `gateway.image.tag` to one of them restarts it after the CA changes, `kubectl -n mica-gateway rollout restart daemonset/sluice`.

Our own test cluster's values are `deploy/helm/mica/ci/test-cluster-values.yaml`: Talos nodes with the state on a user volume at `/var/mnt/mica-state` without verity, and the taint `mica.garam.sh/bot`.

## Install

From the registry, at the tag's version without its `v`, or from the checked `.tgz`:

```
helm install mica oci://registry.garam.sh/mica/charts/mica --version <version> \
  --namespace mica-system --create-namespace --values <your values>
helm install mica mica-chart-<tag>.tgz --namespace mica-system --create-namespace --values <your values>
```

`deploy/helm/mica` in a checkout is the same chart at version `0.0.0-dev`, whose images no release built.

The chart installs the CRDs, the RuntimeClasses, agent-sandbox's controller, `mica-controller` and its webhooks, the node agent DaemonSet and the gateway DaemonSet. MICA's CRDs carry `helm.sh/resource-policy: keep`, so an uninstall leaves them and the objects of their kinds, and `argocd.argoproj.io/sync-options: Prune=false`, so an Argo CD prune does too.

## Pod Security

The node agent's Pod is privileged and uses the host's network and PID namespaces, and the gateway's Pod uses the host's network and `hostPath` volumes (`deploy/helm/mica/templates/node.yaml`, `gateway.yaml`). The level `baseline` refuses `hostNetwork`, `hostPID`, `hostPath` and privileged containers (Kubernetes' Pod Security Standards), so a cluster that enforces `baseline` or `restricted` by default refuses these Pods in a namespace without a label that admits them. The chart labels the namespaces it makes `pod-security.kubernetes.io/enforce`, `audit` and `warn` at `privileged`, the one level that admits them, and `gateway.podSecurity` and `podSecurity` set each mode.

- The gateway's namespace, `gateway.namespace`, is always made by the chart and carries `gateway.podSecurity`.
- The release's namespace carries `podSecurity` only when the chart makes it, `createNamespace: true` (the plain manifests). `helm install --create-namespace` makes it without the chart's labels: label it yourself, `kubectl label namespace mica-system pod-security.kubernetes.io/enforce=privileged`, or make it first.

## The signing policy

The cluster's signing policy is the operator's ([ADR 0149](../architecture/adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md)): one cluster-scoped `TrustPolicy` named `default`, which the node agent reads before it runs a workspace plugin and `mica-controller`'s image webhook reads before it admits an image. No policy trusts nothing and requires nothing, so a signature is checked and reported and nothing is refused. Name the signers you trust, and set `requireSignature` once every image and plugin your workspaces use is signed by one of them:

```yaml
apiVersion: sandbox.garam.sh/v1alpha1
kind: TrustPolicy
metadata:
  name: default
spec:
  requireSignature: true
  cosign:
    identities:
      - issuer: https://token.actions.githubusercontent.com
        subjectRegExp: '^https://github\.com/garamsh/mica/\.github/workflows/release\.yml@refs/tags/'
```

The fields are in `lib/workspaceapi/trustpolicies.yaml`: cosign public keys or keyless identities with an optional Sigstore trusted root, and Notation certificates with their identities. A policy holds no secret. A key, certificate or identity `mica-controller` cannot read verifies no image: with `requireSignature` every new image is refused naming it, and without it the Pod is admitted with a warning naming it. MICA's chart grants garam nothing on it; garam's chart may let garam write it where you turn that on in its values.

## Plugins in your own registry

Plugins your workspaces use come from the registry their references name. To serve them from a registry of your own, copy a build's OCI layout there with `mica plugin push <layout> <repository>`. A blob over `--chunk-bytes`, 50 MiB by default, is uploaded in chunks of that size, so no request body is larger. A registry behind a proxy with a smaller body limit needs `--chunk-bytes` below it: Cloudflare's edge refuses a body over 100 MB, so `--chunk-bytes` over 100000000 is refused. The registry has to take the OCI distribution's chunked upload, which zot and the CNCF distribution registry do.

## Connecting the cluster to garam

MICA does not connect to garam, and garam has no access to the cluster through MICA's chart. Connecting is garam's install, which you run on this cluster after MICA's: follow garam's setup guide, [garamsh/garam#2996](https://github.com/garamsh/garam/issues/2996). The values of MICA's chart a connection may set are `tokenBroker` (§The token broker's CA), `gateway.events.sink` with `gateway.events.tokenSecretName`, and `node.nodeAPI.authorization.authzen.url`; garam's guide says which it needs and what to put in them. garam reads your `ModelProvider`s and never their keys ([cluster-keys.md](./cluster-keys.md)).

## Moving from EgressRoute to ModelProvider

A release that reads `ModelProvider` reads no `EgressRoute` ([ADR 0229](../architecture/adr/0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md)). An `EgressRoute` with `llm` becomes a `ModelProvider` of the same name, so no `EgressPolicy` changes: `hosts[0]` is `host`, the fields of `llm` move up into `spec`, `limits` goes, and `secretRef` stays. An `EgressRoute` without `llm` has no `ModelProvider`, and no credential is put in for it after the upgrade. A workspace no longer reaches a model API's host unless its policy's `hosts` name it.

The CRD commands are checked by `controller/tests/chart_crd_test.go` against an API server. No step was run on a cluster with nodes, or under Argo CD.

1. **Under Argo CD with pruning, keep the old CRD first.** A prune does not read `helm.sh/resource-policy`, and the new chart no longer holds this CRD, so without this the prune deletes it and every `EgressRoute`:

   ```
   kubectl annotate crd egressroutes.sandbox.garam.sh --overwrite argocd.argoproj.io/sync-options=Prune=false
   ```

2. **Apply the `ModelProvider` CRD alone**, from the new release's checked chart:

   ```
   tar -xzOf mica-chart-<tag>.tgz mica/files/crds/modelproviders.yaml | kubectl apply --server-side -f -
   ```

   Where Helm installs the chart, give the CRD to your release, or the upgrade refuses it with "invalid ownership metadata":

   ```
   kubectl label crd modelproviders.sandbox.garam.sh app.kubernetes.io/managed-by=Helm
   kubectl annotate crd modelproviders.sandbox.garam.sh meta.helm.sh/release-name=mica meta.helm.sh/release-namespace=mica-system \
     helm.sh/resource-policy=keep argocd.argoproj.io/sync-options=Prune=false
   ```

3. **Write the `ModelProvider`s** ([cluster-keys.md](./cluster-keys.md) §Registering a model API), beside the `EgressRoute`s, which stay. The release you run does not read them, so they show no `Ready` yet.
4. **Upgrade the chart** ([cluster-upgrade.md](./cluster-upgrade.md) §Upgrade the chart). The new chart grants no node agent `egressroutes`, and its node agent and its gateway take a table only from each other, so until both are replaced on a node no table is set there: a new workspace reaches nothing through the gateway, a changed key is not applied, and after the gateway restarted no workspace reaches anything.
5. **Check.** `kubectl get modelproviders` shows each `Ready` `True` `Accepted`. From a workspace whose policy names one, a model request at the LLM listener is answered, and a request to the provider's host, where the policy's `hosts` do not name it, is refused.
6. **Delete the old kind**, once you will not go back:

   ```
   kubectl delete egressroutes --all
   kubectl delete crd egressroutes.sandbox.garam.sh
   ```

**Going back**, before step 6, is the previous release's chart ([cluster-upgrade.md](./cluster-upgrade.md) §Going back): the `EgressRoute`s are still there and it reads them. The `ModelProvider`s stay, unread. The same gap opens in this direction: the previous chart grants no node agent `modelproviders`, so no table is set on a node until both are replaced. After step 6, apply the previous chart first, then write the `EgressRoute`s again.

## Turning on internet egress

A workspace's program that knows no proxy also reaches the names and ports its policy's `hosts` list, directly, with no internet egress.

Set `node.egressForbidden` to every range of the installation's own, and `node.egressInternal` to what a workspace may still reach inside them. The chart refuses a value that is not a range, a `name:port` or an `address:port`, and a destination named twice. A name in `node.egressInternal`, and the `host` of every `ModelProvider`, must not resolve to a Sandbox's Pod or to a Service in front of one: the addresses the gateway refuses as another workspace's are the Machines', and a Pod's address, where a Sandbox's wake ports are served, is not among them.

A digest may follow the version in `gateway.image.tag`, as `<version>@sha256:<digest>`; with `node.egressForbidden` set, a tag that keeps internet egress off, a digest alone among them, is named in a `WARNING` of the render and of the install notes.

The chart applies both sides, and keep `gateway.image.tag` at the chart's own unless it is later: a gateway before the release the chart pins refuses the node agent's table. `kubectl get runtimeclass mica-light -o yaml` shows `internet-egress/v1` in its capabilities as soon as the chart is applied, while the two DaemonSets are replaced node by node; until a node has both of the new release, its gateway takes no table from its node agent, so a new workspace there reaches nothing through it, and after the gateway restarted none does. Set `internet: true` on a policy once both rollouts ended:

```
kubectl -n mica-system rollout status daemonset/mica-node
kubectl -n mica-gateway rollout status daemonset/sluice
```

A workspace whose `EgressPolicy` sets `internet: true` then reaches public addresses. Upgrade in the order of §Moving from EgressRoute to ModelProvider when you come from a release that reads `EgressRoute`.

**Going back** to a chart before internet egress, empty `node.egressForbidden` first and apply that: the capability is no longer announced and no workspace is on the internet. Then apply the previous chart ([cluster-upgrade.md](./cluster-upgrade.md) §Going back). Its `EgressPolicy` CRD has no `internet` and no `connections`, so the API server drops both from every policy written after it.

**Limiting a name to its ports.** Set `gateway.limitedNames` for an installation behind one public address, so that that address reaches only the ports it publishes:

```
gateway:
  limitedNames:
    - name: www.example.com
      ports: [80, 443]
```

A workspace then reaches the addresses of each name listed only on that name's ports, and every other port of them is refused. The chart passes each to the gateway as `--limited-name`, which a gateway knows from v0.1.0-dev.10: with a list that is not empty, a `gateway.image.tag` not read as that release or later, a digest alone among them, fails the render. The chart also refuses a name that is not a lowercase DNS name, a name given twice, and a name without a port from 1 to 65535.

How sluice v0.1.0-dev.12 applies the list is in its ADR 0026 (garamsh/sluice):

- Leave the address a name leads to out of `node.egressForbidden`, though the paragraph above asks for the installation's own ranges there: a range that holds it closes every port of it, the listed ones too.
- While the gateway finds no public address for a name, a workspace reaches no public destination its `EgressPolicy`'s `hosts` do not name. So it is until the first lookup finds one, and again once 10 minutes pass without one that does: a misspelled name, a name answered with private addresses only, or a failing IPv4 or IPv6 lookup does this on every node while the render succeeds. The gateway looks up through the cluster's DNS (`ClusterFirstWithHostNet`), so the name must resolve there to its public address. The gateway logs `egress limited name` when a name is found, fails or is not known.
- A new address of a name is open on every port until a lookup finds it, so keep the record's TTL short.

**Going back** with a list that is not empty, empty it and apply that first. A chart without this value passes no flag, so the limit ends and every port of those addresses is open to a workspace again; a gateway before v0.1.0-dev.10 does not start with the flag.

## Reaching a node's API

A Pod that goes through the gateway calls the node API of its node with a connection's token. It takes a gateway of v0.1.0-dev.18 or later, and each of these:

- `node.nodeAPI.endpoint` empty, or naming the node's own IP at the node API's port.
- The node's `<node IP>:7443` in `node.egressInternal`, for each node. The list is the installation's, so with every node in it an `EgressPolicy` may name the node API of another node as well.
- The same in the `EgressPolicy`'s `hosts` and in the `hosts` of the connection.
- The authority of the node API's certificate, which holds the node's IP, in a ConfigMap of the gateway's namespace that `gateway.destinationCAs` names:

```
gateway:
  destinationCAs:
    - hosts: ["192.0.2.7:7443"]
      configMap: node-api-ca
      key: ca.crt
```

A container calls `https://<node IP>:7443` through its door, with the gateway's CA. A VM is given no CA of the gateway's, so it calls `http://<node IP>:7443` through the gateway's proxy, and the gateway goes on over TLS with the token put in.

- The node API sees such a call come from the node's IP, which a decision server reads as `remote_address`. Write no rule of it that trusts the nodes' addresses.
- `mica-node` takes the node's IP when it starts. After the address changes, restart the node agent.
- The gateway reads a CA file again at each new connection, and keeps the CA it last read while the file is gone or holds no certificate. To withdraw a CA, take its entry out of `gateway.destinationCAs` and apply the chart, which restarts the gateway. A deleted ConfigMap alone takes effect only once the gateway restarts (`kubectl -n mica-gateway rollout restart daemonset/sluice`).

## The gateway's socket in a container

A container of a Pod that is no VM reaches what an `EgressPolicy` of its namespace allows through a socket of the gateway on its node ([ADR 0261](../architecture/adr/0261-a-container-of-a-pod-that-is-not-a-vm-gets-its-gateway-socket-through-an-ephemeral-csi-volume-that-names-its-egresspolicy-amending-adr-0174-items-2-and-7.md)). Set `gateway.containerSockets.enabled=true`, and have the Pod name the policy in a volume that one container mounts:

```yaml
spec:
  nodeSelector: {mica.garam.sh/node: "true"}
  containers:
    - name: app
      volumeMounts:
        - {name: gateway, mountPath: /run/sandbox/gateway, readOnly: true}
  volumes:
    - name: gateway
      csi:
        driver: gateway-socket.sandbox.garam.sh
        readOnly: true
        volumeAttributes: {egressPolicy: web}
```

- `/run/sandbox/gateway/gateway.sock` is an HTTP proxy on a Unix socket: the program connects to it and asks with `CONNECT`, or with the whole URL for plain HTTP. It takes no DNS and no UDP.
- `/run/sandbox/gateway/llm.sock` is an HTTP server on a Unix socket, for the model APIs of the policy's `routes`: the program asks it for `/llm/<name>/<the API's path>` with the placeholder `{sandbox-route:<name>}` in place of the key.
- For one of the policy's `connections` the program sends the placeholder `{sandbox-route:<name>}` in place of the token. Over `https://` it also trusts `/run/sandbox/gateway/ca.pem`, the certificate the gateway answers with for the connection's hosts; the file is there only where the policy names a connection, and is made anew where the gateway made its CA anew, so a program reads it again when it connects anew. With the whole URL of `http://<host>/` the gateway itself goes on over TLS, and the program needs no certificate. The gateway makes the CA for the hosts of the policy's connections as they were first: a host added to a connection later takes a token only in a Pod made after it.
- The token broker is told the container, by its Pod's uid and its own name, in place of a Sandbox and a principal, and decides by its own record of the Pod ([ADR 0261](../architecture/adr/0261-a-container-of-a-pod-that-is-not-a-vm-gets-its-gateway-socket-through-an-ephemeral-csi-volume-that-names-its-egresspolicy-amending-adr-0174-items-2-and-7.md) items 10 to 12). A broker built before sluice v0.1.0-dev.16 refuses it.
- The `nodeSelector` is the chart's own, where only some nodes have MICA: the scheduler does not know which do, and a Pod elsewhere waits.
- A Pod that waits says why in its events (`kubectl describe pod`). Where `gateway.image.tag` names a release before v0.1.0-dev.16, a Pod whose policy names `connections` waits; one that runs gets no token, and waits once the kubelet asks for its volume again, as after the node or the kubelet started again. A policy the namespace does not hold opens a socket that reaches nothing.
- A node has 100 containers with such a socket at most and a Pod 16; a container past the node's waits. There is no limit by namespace: where several owners share the nodes, bound how many Pods each namespace may have with a `ResourceQuota`. Each may take 1/100 of 8 MiB of the gateway's table, with the connections and providers its policy names, in which 256 `hosts` of the longest names fit; one whose policy takes more reaches nothing until the policy is smaller.
- The node needs Linux 5.12 or later, which says what is mounted at a place. A node where SELinux enforces was not tried: whether its policy lets a container connect to the gateway's socket is not known.
- The socket closes nothing else: the Pod's own network stays as the cluster's network policies have it.
- Delete the Pods with such a volume before you turn the value off or uninstall MICA. Without the driver the kubelet cannot give their volumes back, and they stay `Terminating`.

## What the gateway holds open

One gateway serves every workspace of its node, and it counts three file descriptors for each connection it carries and keeps 256 for itself. A node of N workspaces that each use their whole bound needs about `3 × N × gateway.maxConnections + 256` descriptors: 307,456 for 100 workspaces at 1024. The chart sets no file limit, so the gateway has what the container runtime gives it. Read it on a node with `grep 'open files' /proc/$(pidof sluice)/limits`. A limit too low does not stop the gateway: it holds fewer connections in all. It lowers what one workspace may hold, and logs `egress holds fewer connections than it is asked to`, only below about `6 × gateway.maxConnections + 256`, 6,400 at 1024. Above that it reaches its total with no such line, and a few busy workspaces can take the whole of it, two of them at 6,400. Where the limit is below what the node needs, raise the runtime's limit or lower `gateway.maxConnections`.

The chart sets no memory limit on the gateway either. Its memory per connection has not been measured; where you set one in `gateway.resources`, plan on 0.1 MiB for each connection you expect open at once, above what the gateway holds at rest, and watch for restarts.

Add the bodies of model requests, which the gateway holds in memory: for each workspace up to `gateway.maxLLMBodiesMiB` and one body of 32 MiB beside it, 160 MiB at the default. A node whose 100 workspaces all did so at once would need 16,000 MiB for them alone; lower the value where the node cannot give it. A request above it is answered 429.

## Plain manifests

`make manifests VERSION=<tag>` packages the chart at that version and renders it into `deploy/manifests/mica-<tag>.yaml`, with the namespace `mica-system` and the webhook's pair from cert-manager, so the file holds no private key. Apply it with `kubectl apply --server-side -f`. The file is rendered without a cluster, so the node check above does not run: check `kubectl get node -o jsonpath='{.items[*].status.runtimeHandlers[*].name}'` names `mica-light` and `mica-computer` first.

## Uninstall

The rehearsal on a k3s node (garamsh/mica#1119) ran `helm uninstall` and `apt purge mica-node` and found the k3s template, `/var/lib/mica`, `/run/mica` and the CRDs left. The commands below that remove those were not run.

1. Delete the workspaces (`SandboxClaim`s, `SandboxWarmPool`s and `Sandbox`es), and the Pods with a volume of the driver `gateway-socket.sandbox.garam.sh`, while the chart still runs.
2. `helm uninstall mica --namespace mica-system`. It deletes the gateway's namespace with the Secrets in it, the gateway's key where you made one and the providers' keys among them, so keep a copy of any you need. The gateway's address stays on each node's loopback interface until the node restarts.
3. On each node, remove the package where one was installed, `sudo apt purge mica-node` or `sudo dnf remove mica-node`, then the directories the chart's Pods wrote: `sudo rm -rf /var/lib/mica /run/mica /var/lib/sluice/state /run/sluice`. Where you set `node.stateDir`, remove that directory in place of `/var/lib/mica`. A Talos node has no shell, and this step does not cover it.
4. On a k3s node, remove the template you copied, `sudo rm /var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.tmpl`, or only the two `runtimes` tables you added to a template of your own, then restart `k3s` or `k3s-agent`. On a kubeadm node, restart containerd.
5. Delete the CRDs, which Helm keeps. **Deleting a CRD deletes every object of its kind in the cluster.** Leave agent-sandbox's four, the last four below, where anything else uses them.

   ```
   kubectl delete crd \
     egresspolicies.sandbox.garam.sh modelproviders.sandbox.garam.sh \
     sandboxsnapshots.sandbox.garam.sh trustpolicies.sandbox.garam.sh \
     sandboxes.agents.x-k8s.io sandboxclaims.extensions.agents.x-k8s.io \
     sandboxtemplates.extensions.agents.x-k8s.io sandboxwarmpools.extensions.agents.x-k8s.io
   ```
