# trust

Checks a plugin's or an image's cosign and Notation signatures against a cluster's `TrustPolicy` ([ADR 0149](../../docs/architecture/adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md)).

- `NewPolicy` parses a `workspaceapi.TrustPolicySpec`; the zero `Policy` trusts nothing and requires nothing.
- `Policy.Verify` takes an artifact's sha256 digest and the signature blobs its caller fetched from the registry, each with its media type, and answers `Verified`, `Unsigned` or `Untrusted`, and whether the artifact is allowed. It reaches no registry and no network.
- `ReadSignatures` reads those blobs from a registry repository: the cosign and Notation signature referrers among the referrers its caller listed, at most 16 by digest, each manifest at most 64 KiB and each blob at most 1 MiB. It is the package's one call that reaches a registry; `mica-controller`'s image webhooks and `mica-node`'s plugin pull both use it.
- `cosign.go` reads a Sigstore bundle by a trusted key or keyless identity; `sigstore_trusted_root.json` is the public-good Sigstore root used when the policy names none.
- `notation.go` reads a JWS or COSE envelope of the `notary.x509` scheme; revocation is not checked.
