# trust

Checks a plugin's or an image's cosign and Notation signatures against a cluster's `TrustPolicy` ([ADR 0149](../../docs/architecture/adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md)).

- `NewPolicy` parses a `workspaceapi.TrustPolicySpec`; the zero `Policy` trusts nothing and requires nothing.
- `Policy.Verify` takes an artifact's sha256 digest and the signature blobs its caller fetched from the registry, each with its media type, and answers `Verified`, `Unsigned` or `Untrusted`, and whether the artifact is allowed. It reaches no registry and no network.
- `cosign.go` reads a Sigstore bundle by a trusted key or keyless identity; `sigstore_trusted_root.json` is the public-good Sigstore root used when the policy names none.
- `notation.go` reads a JWS or COSE envelope of the `notary.x509` scheme; revocation is not checked.
