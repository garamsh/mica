# Engine plugins

Devcontainer Features that put an agent engine into a workspace VM on a cluster, where the engine runs inside the VM with its own tools ([ADR 0123](../../docs/architecture/adr/0123-the-guest-agent-serves-the-workspace-mcp-shell-files-terminal-and-ports-to-an-engine-on-the-pc-or-in-the-vm-with-a-short-token-the-node-agent-issues-and-a-desktop-engine-runs-on-the-pc-amending-adr-0118-item-11-and-adr-0119-item-3.md) item 7, [ADR 0124](../../docs/architecture/adr/0124-the-first-version-of-mica-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mica-run-on-its-own-with-a-unix-socket-per-workspace.md) item 9). Each is built into a plugin by `mica plugin build` ([ADR 0152](../../docs/architecture/adr/0152-mica-plugin-build-installs-a-feature-in-a-builder-machine-keeps-its-writes-under-usr-opt-and-etc-by-a-snapshot-diff-and-plugin-push-signs-with-a-key-as-a-sigstore-bundle-referrer.md)); which of them a release publishes is decided per vendor licence and is not made here.

- `claude-code/` — Anthropic's Claude Code, by its official installer, the binary copied out of the installer's home unchanged; the auto-updater is off, since the layer is read-only.
- `codex/` — OpenAI's Codex CLI, its official statically linked release binary, unchanged.
- `install-test.sh` — runs both `install.sh` against stand-in downloads; `make test` runs it.

Each says in its `devcontainer-feature.json` that it is an engine, `customizations.mica.engine: true`. A workspace that turns it on gets the annotation `sandbox.garam.sh/engine-inside: "true"`, which is never taken off, and no `SandboxSnapshot` is taken of it from then on: a person may sign in to the engine, and what they signed in to is not copied ([ADR 0256](../../docs/architecture/adr/0256-a-sandbox-with-an-engine-inside-carries-an-annotation-that-is-never-taken-off-which-mica-node-sets-before-it-turns-on-an-engine-plugin-and-no-sandboxsnapshot-is-taken-of-it-amending-adr-0169-item-3.md)). A `Sandbox` whose image holds an engine is given the annotation by whoever makes it.

Both take `version` (the vendor's channel or a release) and `prefix` (`/usr/local`). A base needs bash, curl and tar.

## Building

```sh
node="--runtime /run/mica/micad.sock --egress-control /run/mica-build/sluice.sock --egress-listen 10.77.255.1"
mica plugin build ./plugins/engines/claude-code --base <image>@sha256:<digest> --output ./out/claude-code $node
mica plugin build ./plugins/engines/codex --option version=0.46.0 --base <image>@sha256:<digest> --output ./out/codex $node
```

Both download the vendor's program, which the builder VM does through the egress gateway that the two `--egress` flags name ([install.md](../../docs/operations/install.md) §Give its Machines a way out).

## Run settings

An engine's API key never enters the VM ([ADR 0119](../../docs/architecture/adr/0119-an-organizations-bot-uses-claude-with-an-api-key-by-default-and-a-subscription-only-through-a-sign-in-inside-its-workspace-and-a-desktop-personal-bots-login-is-being-checked-amending-adr-0118-item-11.md) items 1 and 4). The cluster's administrator registers the key in a `ModelProvider` ([ADR 0229](../../docs/architecture/adr/0229-a-model-api-is-a-cluster-scoped-modelprovider-which-takes-egressroutes-place-and-adds-no-host-to-the-workspaces-that-name-it.md)); the workspace's run configuration holds the placeholder `{sandbox-route:<provider>}` as the engine's key, and the gateway's LLM listener, `http://<gateway.listenAddress>:<gateway.llmPort>/llm/<provider>/`, as the engine's API base. The listener takes the placeholder in `x-api-key` or as a bearer token, puts the key in for a model the provider allows, and sends the request to the provider's `host`, below its `basePath` and with the key in its `keyHeader` where it names them ([cluster-keys.md](../../docs/operations/cluster-keys.md) §A gateway of many models). A provider with `remoteTools: deny` refuses a request that asks the model API to run a tool itself, an engine's web search among them (§Tools the model API runs itself there).

The administrator's part, once per cluster:

```yaml
apiVersion: v1
kind: Secret
metadata: {name: anthropic-key, namespace: mica-gateway}
stringData: {key: <the organization's Anthropic API key>}
---
apiVersion: sandbox.garam.sh/v1alpha1
kind: ModelProvider
metadata: {name: anthropic}
spec:
  provider: anthropic
  host: api.anthropic.com
  allowedModels: [claude-sonnet-4-5, claude-haiku-4-5]
  secretRef: {name: anthropic-key, key: key}
---
apiVersion: v1
kind: Secret
metadata: {name: openai-key, namespace: mica-gateway}
stringData: {key: <the organization's OpenAI API key>}
---
apiVersion: sandbox.garam.sh/v1alpha1
kind: ModelProvider
metadata: {name: openai}
spec:
  provider: openai
  host: api.openai.com
  allowedModels: [gpt-5-codex]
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

- Every model the engine names must be in the provider's `allowedModels`, its small model included (Claude Code's `ANTHROPIC_DEFAULT_HAIKU_MODEL`): the listener refuses any other, and a request without a `model`, such as a `GET` of the model list, with 403.
- `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC` keeps Claude Code from hosts the policy does not name; the engine's configuration files and the MCP servers it is given are garam's adapter's.
- `NO_PROXY` matters only where the workspace also has a proxy variable; the LLM listener is reached directly.
