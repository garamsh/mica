# Installing mvmd on a Kubernetes cluster

How the operator installs mvmd's install bundle on a cluster they run: what the cluster needs first, the Secrets the operator makes, the chart's values, and the plain manifests for an operator without Helm ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 4). The cluster and its nodes are the operator's; this document says what mvmd needs of them.

Checked by reading `deploy/helm/mvmd/` and by `make test-controller`, which lints the chart, renders it under the default values, the test cluster's (`ci/test-cluster-values.yaml`) and every option on, and creates every rendered object on an envtest API server of Kubernetes 1.36. Nothing here was installed on a real cluster: the images the chart names are not built by a release yet, and no step below was run on a node.

## Contents
- Before the install
- The Secrets the operator makes
- Values
- Install
- Upgrade
- Plain manifests

## Before the install

| Need | What meets it |
|---|---|
| Kubernetes 1.35 or later | in-place Pod resize is GA there; the chart refuses an older cluster by name |
| Each workspace node prepared and labelled | [kubernetes-node.md](./kubernetes-node.md): the requirements, the shim and its runtime handlers, the label `mvmd.garam.sh/node=true` (the value `nodeSelector`) |
| The state directory on each node | the value `node.stateDir`, an ext4 with fs-verity for the image cache, or any file system with `node.imageStore.integrity: digest-at-pull` ([ADR 0171](../architecture/adr/0171-an-operator-may-choose-an-image-cache-checked-by-a-digest-taken-at-pull-on-a-node-whose-kernel-has-no-fs-verity-amending-adr-0008.md)) |
| cert-manager, only with `controller.webhook.certManager.enabled` | an issuer the value `controller.webhook.certManager.issuerRef` names, or none, and the chart makes a self-signed one |

At install and upgrade the chart reads each selected node: one whose kubelet reports runtime handlers without `mvmd-light` and `mvmd-computer` refuses the install, naming the node. `helm template` and a dry run read no node.

## The Secrets the operator makes

The chart makes no Secret holding a value of the operator's.

| Secret | Namespace | What it holds |
|---|---|---|
| `gateway.keySecretName` (`sluice-keys`) | `gateway.namespace` (`mvmd-gateway`) | the gateway's X25519 private keys, one PKCS#8 PEM per key, made with `openssl genpkey -algorithm X25519 -out gateway.pem` on a machine the operator trusts with it |
| each EgressRoute's `secretRef` | `gateway.namespace` | a route's credential, which only the node agent reads and seals to the gateway's key |
| `node.nodeAPI.tlsSecretName` | the release's | the node API's serving pair (`kubernetes.io/tls`) from the operator's CA |
| `gateway.events.tokenSecretName` | `gateway.namespace` | the bearer token, key `token`, sent to the CloudEvents sink |

The gateway's namespace is made by the chart; a Secret in it is made after the namespace exists, before the gateway needs it.

## Values

`deploy/helm/mvmd/values.yaml` names every value and what it does. The ones an install usually sets:

| Value | Purpose |
|---|---|
| `nodeSelector`, `tolerations` | the nodes mvmd runs on, and a taint the operator keeps them for workspaces with |
| `node.stateDir`, `node.imageStore` | the state directory on the node, mounted at the same path in the Pod, and the image cache's integrity mode |
| `node.handlers.<handler>.config` | each handler's mvmd configuration beside what the chart sets: the VMM, kernels, initrds and network |
| `node.nodeAPI` | the node API's serving pair, authentication, authorization (an AuthZEN decision server in `authorization.authzen.url`, optional) and preview URL template |
| `gateway.listenAddress` | the node address the gateway listens on; set, the node agent sets the gateway's table |
| `gateway.events.sink` | the CloudEvents sink of the gateway's usage and limits |
| `tokenBroker.address`, `tokenBroker.audience` | the app token broker the operator's caller runs, and the audience of the gateway's ServiceAccount token for it ([ADR 0174](../architecture/adr/0174-the-egress-gateway-asks-a-token-broker-its-caller-runs-for-a-short-lived-access-token-of-an-app-an-organization-connected-and-the-node-agent-gives-it-each-vms-sandbox-and-principal.md) item 8); empty, no broker is set |
| `tokenBroker.ca.configMap`, `tokenBroker.ca.key` (`ca.crt`) | a ConfigMap in `gateway.namespace` holding the PEM roots a `dns:///` broker's certificate chains to, mounted on the gateway as `--token-broker-ca-file`; empty, the gateway trusts the host's roots (§The token broker's CA) |

### The token broker's CA

A broker reached at `dns:///` is verified against the roots in `--token-broker-ca-file`. A broker that signs its own serving certificate, as garam's connector does, is trusted only through `tokenBroker.ca`. Kubernetes mounts a ConfigMap of the Pod's own namespace alone, so the ConfigMap must be in `gateway.namespace` (`mvmd-gateway`). With a `dns:///` address and no CA, the chart still installs, and warns in the rendered manifest and in the notes `helm install` prints.

When the broker is garam's connector, its chart writes the ConfigMap `<release>-token-broker` with key `ca.crt` into each namespace of its `connector.tokenBroker.caNamespaces` (default `[mvmd-gateway]`), and keeps it in step with its serving certificates (garamsh/garam#3131). Install mvmd first, so the namespace exists. For a garam release `garam` in `garam-system`, the connector's `<release>-token-broker` holds these values:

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
kubectl -n mvmd-gateway create configmap broker-ca --from-file=ca.crt=broker-ca.crt
```

and setting `tokenBroker.ca.configMap: broker-ca`, or have a tool such as trust-manager keep it there. A copy made by hand does not follow the broker's certificate when it is replaced. garam's connector issues a new certificate each time it starts and replaces it every 60 days. sluice releases after v0.1.0-dev.3 read the CA file again at each new connection to the broker and keep the connections open (garamsh/sluice#23), so the gateway follows the ConfigMap with no restart once `host/go.mod` pins such a release. sluice v0.1.0-dev.3, which this chart's `gateway.image.tag` names until then, reads the file once, at start: restart it after the CA changes, `kubectl -n mvmd-gateway rollout restart daemonset/sluice`.

Our own test cluster's values are `deploy/helm/mvmd/ci/test-cluster-values.yaml`: Talos nodes with the state on a user volume at `/var/mnt/mvmd-state` without verity, and the taint `mvmd.garam.sh/bot`.

## Install

```
helm install mvmd deploy/helm/mvmd --namespace mvmd-system --create-namespace --values <your values>
```

The chart installs the CRDs, the RuntimeClasses, agent-sandbox's controller, `mvm-controller` and its webhooks, the node agent DaemonSet and the gateway DaemonSet. mvmd's CRDs carry `helm.sh/resource-policy: keep`, so an uninstall leaves them and the objects of their kinds.

## Upgrade

An upgrade replaces mvmd's parts in one order: the CRDs, then `mvm-controller` and its webhook, then the gateway, then each node's agent and shim, and a node agent runs within one minor release of the controller ([ADR 0120](../architecture/adr/0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) item 6, [ADR 0188](../architecture/adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mvmctl-checks-upgrades-and-suspends-a-rebooting-node.md)). Before replacing anything, run

```
mvmctl cluster upgrade-check --to <tag> [--kubeconfig <file>] [--context <name>]
```

It reads the cluster your kubeconfig names, prints the steps in that order with the release each part runs now, and exits 1 where the order is already broken, a node agent is more than one minor behind `<tag>`, a node's `mvmd.garam.sh/ReleaseWindow` condition is `False`, a release cannot be read, or `<tag>` is older than the CRDs. A cluster installed by a chart from before this check carries none of the labels it reads, so it is refused as not readable until that chart is upgraded once. A node whose OS is Talos is marked rebooting: its upgrade reboots it, so suspend its workspaces first. The check replaces nothing; `helm upgrade` with the new chart does, and the chart's CRDs are templates, so Helm applies them first. A node agent outside the controller's window refuses new containers, keeps the VMs it holds, and says so in that condition.

Before a node reboots, for an upgrade of its OS or any other reason, run

```
mvmctl cluster suspend-node <node> [--timeout 10m]
```

It cordons the node and makes each running Sandbox whose Pod of an mvmd RuntimeClass runs there `Suspended`, so the node agent writes the VM's memory and disk to the node's disk and its Pod ends ([ADR 0187](../architecture/adr/0187-a-suspended-sandboxs-vm-is-snapshotted-by-the-node-agent-before-its-pods-kill-named-in-an-annotation-and-restored-into-the-next-pod-pinned-to-the-node-by-required-node-affinity-amending-adr-0118-item-2.md)). It exits 1 naming each Sandbox whose VM was not kept in time, with the node agent's last `SuspendSnapshotFailed` event; those Sandboxes are `Suspended` all the same and boot afresh when resumed. Reboot the node with your own tool, then run `mvmctl cluster resume-node <node>`: it sets those Sandboxes `Running` again, and each Pod returns to the node, where its VM is restored. It uncordons the node only if `suspend-node` cordoned it. A Sandbox suspended before `suspend-node` ran stays `Suspended`. Running `suspend-node` again after a failure waits again for each Sandbox it marked, and fails again for one whose VM was not kept.

## Plain manifests

`make manifests VERSION=<tag>` packages the chart at that version and renders it into `deploy/manifests/mvmd-<tag>.yaml`, with the namespace `mvmd-system` and the webhook's pair from cert-manager, so the file holds no private key. Apply it with `kubectl apply --server-side -f`. The file is rendered without a cluster, so the node check above does not run: check `kubectl get node -o jsonpath='{.items[*].status.runtimeHandlers[*].name}'` names `mvmd-light` and `mvmd-computer` first.
