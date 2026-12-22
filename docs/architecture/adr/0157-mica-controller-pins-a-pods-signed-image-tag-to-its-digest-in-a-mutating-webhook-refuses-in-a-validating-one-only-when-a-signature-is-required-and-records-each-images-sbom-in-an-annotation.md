# ADR 0157: `mica-controller` pins a Pod's signed image tag to its digest in a mutating webhook, refuses in a validating one only when a signature is required, and records each image's SBOM in an annotation

> Status: accepted
> Date: 2026-12-17

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0118](./0118-a-workspace-is-an-agent-sandbox-sandbox-on-a-mica-runtimeclass-on-a-desktop-and-on-a-cluster-and-our-sleep-depths-node-wake-and-template-restore-go-under-it-through-its-extension-points-from-the-first-version.md) item 15 has a cluster check cosign or Notation image signatures by an admission policy, off by default, and record the SBOM either way. [ADR 0149](./0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md) leaves the fetching of signatures to each caller of `lib/trust`. garamsh/mica#1072 asks `mica-controller` (#1079) to resolve each image of a Pod of a MICA RuntimeClass to a digest, check it, replace a tag by the digest it verified in one webhook and refuse in another, record the SBOM in `mica.garam.sh/sbom`, and refuse on a registry failure or timeout only when a signature is required. Left open: when a tag is replaced, what an update is checked for, where the signatures and the SBOM are looked for, how the annotation holds several containers, and what happens when the `TrustPolicy` cannot be read.

## Decision

1. **Two webhooks on a Pod's create and update.** `/mutate-pod-image` (mutating, never refusing) replaces a tag by `<image as written>@<digest>` only when a trusted signer signed that digest, and writes the annotation. `/validate-pod-image` (validating) judges the Pod after every mutation: with `requireSignature` it refuses an image not verified, one it could not check, and a verified image that still names no digest; without it, it allows and returns an admission warning for each image not verified when the cluster has a `TrustPolicy`.
2. **Only new images are checked.** A create checks every container, init container and ephemeral container; an update checks only an image that differs from the one the old Pod ran in the same container, since a running container's image was judged when it came.
3. **The registry is read with the Pod's own pull secrets**, `kubernetes.io/dockerconfigjson` and `kubernetes.io/dockercfg`, from the Pod's namespace through the API server; a missing secret is skipped, as kubelet does. Over HTTPS only, with the system's certificate authorities and `--registry-ca-file`'s.
4. **Signatures and SBOMs are OCI 1.1 referrers of the resolved digest**, read through the referrers API or, where a registry lacks it, the referrers tag schema: a referrer of artifact type `application/vnd.dev.sigstore.bundle.v0.3+json` or `application/vnd.cncf.notary.signature` gives its layers of the three media types `lib/trust` reads, at most 16 such referrers and 1 MiB a blob; the first SPDX, CycloneDX or Syft referrer by digest is the SBOM. An index digest is checked as it is: what is signed is what the tag named.
5. **`mica.garam.sh/sbom` is a JSON object from container name to `<registry>/<repository>@<digest>`**, empty when no container has one. The webhook always writes it, so a Pod cannot bring its own; an update keeps the old Pod's entries for the containers it did not change.
6. **One deadline per Pod**, `--image-check-timeout` (5 s by default), kept below the registration's `timeoutSeconds`. A registry failure, a timeout, an unreadable pull secret or a name that is not an image reference leaves the image unpinned; the validating webhook then refuses only when a signature is required.
7. **An unreadable `TrustPolicy` refuses.** When the API server answers neither the policy nor its absence, whether a signature is required is unknown: the validating webhook refuses with 503 and the mutating one changes nothing. A cluster without the `TrustPolicy` CRD has no policy.

## Consequences

- With requirement on, a Pod runs exactly the digest that was verified, whatever the tag points to by the time kubelet pulls.
- With the requirement off, a Pod's tags stay tags unless signed by a trusted signer, so its pull policy keeps meaning what it meant.
- `mica-controller` reads Secrets in every namespace and the `TrustPolicy`; the chart (#1112) grants it `get` on both, and registers the mutating webhook with `reinvocationPolicy: IfNeeded`.
- Every new Pod of a MICA RuntimeClass costs two registry round trips, one per webhook.

## Signs the decision was wrong

- Operators ask for the requirement per namespace or per registry, or for images signed only in cosign's older `.sig` tag format.
- Registries in use answer the referrers of an index differently from those of its platform manifests often enough that signed images read as `Unsigned`.

## Options considered

- **One validating webhook that only refuses a tag.** Users would have to pin every image themselves; the issue asks the webhook to pin.
- **Pinning every resolved tag, signed or not.** It changes what a Pod pulls on restart without any check gained, and a tag that cannot be resolved would still be a tag.
- **Admitting on an unreadable `TrustPolicy`.** It would turn an API server failure into a way past a required signature.
- **One annotation per container.** Container names are not bounded the way annotation keys are; one key holds them all.
