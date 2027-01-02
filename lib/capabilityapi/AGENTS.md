# Rules for editing this spec

This is a public spec. A change here is a promise to every caller and implementation. The repository's [conventions](../../docs/convention/README.md) apply; these rules add to them.

- English Markdown, plain and short. The module holds no code but its package comment.
- Runner-neutral. Do not name a caller product. Name an implementation only in a "Known implementations" note.
- Only names a caller sees belong here. Node labels and taints, internal ConfigMaps, RuntimeClass names and flags stay in the implementation.
- Every name is under `sandbox.garam.sh`. Capability names are lower-case kebab-case.
- Describe behaviour an implementation really has. Where none has it yet, say so in "Known implementations"; do not invent behaviour.
- Keep the files in step: a capability's names appear in capabilities.md, annotations.md, conformance.md and, for the node API, node-api.md and openapi.yaml together.
- Versions: a compatible change keeps a capability's version and is a minor spec version; an incompatible one bumps the capability to `v<N+1>` and is a major spec version. Before 1.0.0, a release candidate may change a v1 capability in place. Add every change to CHANGELOG.md.
- Conformance IDs are stable. Do not renumber or reuse them.
- A release is tagged `lib/capabilityapi/v<version>`, by the lead after the merge.
