# ADR 0185: `mica plugin build` runs its builder VM on a node's runtime API, fenced by a deadline of its own, superseding ADR 0152 item 2

> Status: accepted; item 1 amended by [ADR 0262](./0262-no-policy-opens-a-way-out-of-a-machine-the-egress-gateway-is-the-only-one-and-an-egress-rule-and-the-settings-of-the-old-way-are-refused-by-name-amending-adr-0231-item-4.md)
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0152](./0152-mica-plugin-build-installs-a-feature-in-a-builder-machine-keeps-its-writes-under-usr-opt-and-etc-by-a-snapshot-diff-and-plugin-push-signs-with-a-key-as-a-sigstore-bundle-referrer.md) item 2 runs `mica plugin build`'s builder VM as a Machine of the Machine API, called with a caller's certificate. garamsh/mica#1148 removes the old cluster: orch, `mica-hostd` and its single-host mode, the signer, the proxy and `lib/machineapi`, so no Machine API is left to call and no caller certificate is issued. The cluster path that stays runs every VM through a node's micad over the runtime API (`lib/runtimeapi`, `v1alpha2`), whose fencing deadline the node's client, the node agent on a cluster, arms before any start ([ADR 0162](./0162-there-is-no-mode-without-the-fencing-deadline-a-standalone-or-development-client-arms-it-once-with-a-long-length-which-the-node-holds-as-the-furthest-expiry-its-clock-can-count.md)). The rest of ADR 0152 (the diff, the layers, the push and the Features' order) does not depend on where the VM runs.

## Decision

1. **The builder VM is a Machine of a node's runtime API.** `mica plugin build --runtime <socket>` dials the Unix socket of the micad the VM runs on, on the node it runs on, such as `/run/mica/light/micad.sock`; the flag is required. For each base it pulls the image by its digest, creates the VM with `/bin/sh -c 'exec sleep infinity'` as its command and an egress policy that reaches every IPv4 and IPv6 prefix, starts it, runs each Feature's `install.sh` through Exec and moves files through ReadFile and WriteFile, and deletes it whatever happens, as ADR 0152 item 2 has it for a Machine.
2. **The VM is fenced by a deadline of its own.** It is created with `fenced`, its own fence is armed before Start (renewal 1) at two minutes, and mica renews it every thirty seconds until it deletes the VM, so a build whose mica is gone leaves the VM running at most two minutes. A renewal that fails is tried at the next tick; the fence lapsing ends the VM, which the build's next call reports.
3. **The node's deadline is its client's.** mica reads the node's deadline first and refuses to build, naming its phase and ADR 0162, when it is not armed; it never arms it, since the node's client holds it.
4. **No certificate.** The socket's file permissions are the only check, as for every client of the runtime API; the build runs as a user who may open it, on the node.

## What this supersedes

- ADR 0152 item 2's "Machine of the Machine API", "calls it as a caller, with the caller's certificate", and the reading in pieces below the API's 16 MiB; the files are moved in the runtime API's streamed pieces instead.
- ADR 0152's first consequence reads: building needs access to a node's runtime API socket and a node with KVM.

## Consequences

- A build runs on a node, by an operator with access to its micad socket, not from a laptop over the network.
- The builder VM counts against the node's resources beside its Sandboxes, and the node agent does not see it.
- A node agent that stops renewing the node's deadline ends the builder VM with the node's other VMs.

## Signs the decision was wrong

- Builders need to build from outside the node often enough that a remote build service is asked for.
- Builder VMs are killed by the node agent's own fencing or resource accounting often enough that builds fail on busy nodes.

## Options considered

- **Keep the Machine API for builds alone.** It would keep `lib/machineapi`, a server and the caller authority that #1148 removes, for one command.
- **Run the build in a Sandbox through the node API.** A Pod would need the API server, the controller and a plugin-less template; a build is an operator's task, not a workspace.
- **Arm the node's deadline from mica when it is not armed.** A build would fence the node's every VM to its own renewals and could end them when it stops.
