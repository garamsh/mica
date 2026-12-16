# ADR 0149: A cluster's `TrustPolicy` is one cluster-scoped resource named `default`, and `lib/trust` checks a Sigstore bundle or a Notation signature the caller fetched, refusing nothing unless a signature is required

> Status: accepted
> Date: 2026-12-16

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 13 makes the trusted signers of plugins and images a cluster-scoped resource of our own, `TrustPolicy` (`mvmd.garam.sh/v1alpha1`), holding cosign or Notation keys and keyless identities and whether a signature is required, not required by default ([ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-an-mvmd-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 15). garamsh/mvmd#1126 asks for the resource and the functions that check a signature against it; the node agent's plugin pull (#1124) and the image webhook (#1072) call them later. [ADR 0124](./0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) item 7 moves a PC's `TrustPolicy` to the next version. Left open: how many policies a cluster has, which signature formats are read, where the functions get the signatures, and what "not required" does with a signature that fails.

## Decision

1. **One policy per cluster, named `default`.** The CRD refuses any other name. No policy is the same as an empty one: nothing trusted, nothing required.
2. **Its owner is the cluster's operator.** mvmd's node agent and image webhook only read it. garam reads it and writes it only where the operator turns that on in garam's chart values, whose RBAC garam's chart makes (garamsh/garam#3001); mvmd's chart grants garam nothing. The CRD's description says so.
3. **cosign is read as a Sigstore bundle** (`application/vnd.dev.sigstore.bundle.v0.3+json`, cosign's format from v3): a PEM public key trusted alone, needing no timestamp, or a keyless identity (a Fulcio certificate's issuer and subject, each exact or a regular expression), checked against the policy's Sigstore trusted root or, without one, the public-good root carried in `lib/trust`, with a transparency log entry, an observed time and a certificate transparency timestamp required.
4. **Notation is read as a JWS or COSE envelope of the `notary.x509` scheme**: a chain valid now that reaches one of the policy's PEM certificates, a signing certificate whose subject holds every attribute of one trusted identity (`*` trusts any), a signature not past its expiry, and a payload whose target digest is the subject's. Revocation is not checked.
5. **`lib/trust` reaches no registry.** Its caller fetches the signatures referring to an artifact and passes them with the artifact's sha256 digest; a blob of another media type is skipped. The node agent and the webhook fetch differently, and the check stays a pure function of the policy, the signatures, the digest and the time.
6. **One trusted signature verifies.** The verdict is `Verified`, `Unsigned` (no signature it reads) or `Untrusted` (every signature failed, each failure kept); it is allowed when `Verified` or when no signature is required. Without a requirement a failed signature refuses nothing and is reported, so a caller records it in a plugin's state or an Event.
7. **No secret is in a policy.** Keys, certificates and roots are public; the policy names no Secret, and a verdict's reason carries no key material.

## Consequences

- An operator turning the requirement on sees, beforehand, which plugins and images would be refused: the verdicts already say `Unsigned` or `Untrusted`.
- A cosign signature in the older format (a `.sig` tag of simple signing) is not read; such an artifact is `Unsigned`.
- The embedded public-good root ages; a cluster whose keyless signers need a newer one sets `trustedRoot`.

## Signs the decision was wrong

- Operators ask for several policies by namespace or registry, or for revocation checks they cannot do without.
- Plugins and images arrive signed in cosign's older format often enough that `Unsigned` misleads.

## Options considered

- **Refusing a failed signature even when none is required.** A bad signature can mean tampering, but an image signed by a vendor the policy does not name would then be refused by a cluster that asked for nothing; the report keeps the evidence without refusing.
- **Several policies merged.** Kubernetes admission policies allow it, but merging asks which requirement wins; one resource answers that by construction.
- **Fetching inside `lib/trust`.** One fetcher would serve two callers that already hold a registry client each, and the check would need the network in its tests.
- **notation-go's verifier.** It reads its trust store and policy from files on disk; notation-core-go's envelope and chain checks take them as values.
