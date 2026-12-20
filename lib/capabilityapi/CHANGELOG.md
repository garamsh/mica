# Changelog

The spec's own versions, [semver](https://semver.org/). Capability versions are in [capabilities.md](capabilities.md).

## 1.0.0-rc.1 (unreleased)

First version.

- Capability announcement: the RuntimeClass annotation `sandbox.garam.sh/capabilities`.
- Basic functions, and v1 of `node-api`, `node-wake`, `suspend-memory`, `snapshot`, `template-restore`, `plugins`, `display`, `grow-disk`, `egress` and `trust-policy`.
- Annotations, conditions and the finalizer under `sandbox.garam.sh`.
- CRDs `EgressPolicy`, `EgressRoute`, `SandboxSnapshot` and `TrustPolicy`, `sandbox.garam.sh/v1alpha1`.
- Workspace node API v1, with problem types `tag:sandbox.garam.sh,2026:node-api/<name>`, the ServiceAccount audience `sandbox-node-api` and the ClusterRole `sandbox-node-api`.
- Conformance statements.

mvmd does not yet size the root disk from `ephemeral-storage` (mvmd#1289, the next dev release), so it does not pass BASE-6 until then.

Candidates for a later version: a machine-readable announcement of which Pod volumes an implementation refuses or ignores (documentation only in v1).

Taken from mvmd's `mvmd.garam.sh` contract with only the names changed, except: `grow-disk` has no implementation yet; the root disk is sized from `ephemeral-storage`; the route placeholder is `{sandbox-route:<name>}`; a patch conflict is `file-conflict` (409) rather than `sandbox-not-running`; egress control is not a basic function; the `WWW-Authenticate` realm is not part of the contract.
