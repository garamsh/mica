# Engine plugins

Devcontainer Features that put an agent engine into a workspace VM on a cluster, where the engine runs inside the VM with its own tools ([ADR 0123](../../docs/architecture/adr/0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) item 7, [ADR 0124](../../docs/architecture/adr/0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9). Each is built into a plugin by `mica plugin build` ([ADR 0152](../../docs/architecture/adr/0152-mica-plugin-build-installs-a-feature-in-a-builder-machine-keeps-its-writes-under-usr-opt-and-etc-by-a-snapshot-diff-and-plugin-push-signs-with-a-key-as-a-sigstore-bundle-referrer.md)); which of them a release publishes is decided per vendor licence and is not made here.

- `claude-code/` — Anthropic's Claude Code, by its official installer, the binary copied out of the installer's home unchanged; the auto-updater is off, since the layer is read-only.
- `codex/` — OpenAI's Codex CLI, its official statically linked release binary, unchanged.
- `install-test.sh` — runs both `install.sh` against stand-in downloads; `make test` runs it.

Both take `version` (the vendor's channel or a release) and `prefix` (`/usr/local`). A base needs bash, curl and tar.

## Building

```sh
api="--machine-api <url> --cert caller.pem --key caller-key.pem --ca ca.pem"
mica plugin build ./plugins/engines/claude-code --base <image>@sha256:<digest> --output ./out $api
mica plugin build ./plugins/engines/codex --option version=0.46.0 --base <image>@sha256:<digest> --output ./out $api
```

## Run settings

An engine's API key never enters the VM ([ADR 0119](../../docs/architecture/adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) items 1 and 4). The cluster's administrator registers the key as a model route ([ADR 0175](../../docs/architecture/adr/0175-a-clusters-administrator-registers-a-model-or-api-route-as-a-cluster-scoped-egressroute-whose-key-is-a-secret-of-the-gateways-namespace-which-the-node-agent-seals-to-its-gateways-key-and-the-caller-sees-only-its-name.md)); the workspace's run configuration holds the route's placeholder, `{sandbox-route:<route>}`, as the engine's key, and the gateway's LLM listener, `http://<gateway.listenAddress>:<gateway.llmPort>/llm/<route>/`, as the engine's API base. The listener takes the placeholder in `x-api-key` or as a bearer token, puts the key in for a model the route allows, and sends the request to the route's host, below the route's `llm.basePath` and with the key in its `llm.keyHeader` where it names them ([cluster-keys.md](../../docs/operations/cluster-keys.md) §A gateway of many models). A route with `llm.remoteTools: deny` refuses a request that asks the model API to run a tool itself, an engine's web search among them (§Tools the model API runs itself there).

The administrator's part, once per cluster:

```yaml
apiVersion: v1
kind: Secret
metadata: {name: anthropic-key, namespace: mica-gateway}
stringData: {key: <the organization's Anthropic API key>}
---
apiVersion: sandbox.garam.sh/v1alpha1
kind: EgressRoute
metadata: {name: anthropic}
spec:
  hosts: [api.anthropic.com]
  llm: {provider: anthropic, allowedModels: [claude-sonnet-4-5, claude-haiku-4-5]}
  secretRef: {name: anthropic-key, key: key}
---
apiVersion: v1
kind: Secret
metadata: {name: openai-key, namespace: mica-gateway}
stringData: {key: <the organization's OpenAI API key>}
---
apiVersion: sandbox.garam.sh/v1alpha1
kind: EgressRoute
metadata: {name: openai}
spec:
  hosts: [api.openai.com]
  llm: {provider: openai, allowedModels: [gpt-5-codex]}
  secretRef: {name: openai-key, key: key}
```

The caller's part, a policy in the workspace's namespace and the Sandbox, which hold names and no value (the chart's `gateway.listenAddress` here `10.77.255.1`, `gateway.llmPort` `3129`):

```yaml
apiVersion: sandbox.garam.sh/v1alpha1
kind: EgressPolicy
metadata: {name: engines, namespace: bots}
spec:
  routes: [anthropic, openai]
---
apiVersion: agents.x-k8s.io/v1alpha1
kind: Sandbox
metadata:
  name: bot-1
  namespace: bots
  annotations:
    sandbox.garam.sh/plugins: >-
      [{"name": "claude-code", "ref": "<repository>/claude-code@sha256:<digest>"},
       {"name": "codex", "ref": "<repository>/codex@sha256:<digest>"}]
spec:
  podTemplate:
    metadata:
      annotations: {sandbox.garam.sh/egress-policy: engines}
    spec:
      runtimeClassName: mica-light
      containers:
        - name: workspace
          image: <base image>@sha256:<digest>
          env:
            - {name: ANTHROPIC_BASE_URL, value: "http://10.77.255.1:3129/llm/anthropic"}
            - {name: ANTHROPIC_API_KEY, value: "{sandbox-route:anthropic}"}
            - {name: CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC, value: "1"}
            - {name: OPENAI_BASE_URL, value: "http://10.77.255.1:3129/llm/openai/v1"}
            - {name: OPENAI_API_KEY, value: "{sandbox-route:openai}"}
            - {name: NO_PROXY, value: "10.77.255.1"}
```

- Every model the engine names must be in the route's `allowedModels`, its small model included (Claude Code's `ANTHROPIC_DEFAULT_HAIKU_MODEL`): the listener refuses any other, and a request without a `model`, such as a `GET` of the model list, with 403.
- `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` keeps Claude Code from hosts the policy does not name; the engine's configuration files and the MCP servers it is given are garam's adapter's.
- `NO_PROXY` matters only where the workspace also has a proxy variable; the LLM listener is reached directly.
