# workspaceapi

The Kubernetes resources of mvmd's own group, `mvmd.garam.sh`, that a workspace's cluster serves ([workspace.md](../../docs/architecture/workspace.md) §Resources of our own).

- `trust_policy.go` is `TrustPolicy` (`v1alpha1`, cluster-scoped), the cluster's trusted signers of plugins and images and whether a signature is required ([ADR 0149](../../docs/architecture/adr/0149-a-clusters-trustpolicy-is-one-cluster-scoped-resource-named-default-and-lib-trust-checks-a-sigstore-bundle-or-a-notation-signature-the-caller-fetched-refusing-nothing-unless-a-signature-is-required.md)). It belongs to the cluster's operator; mvmd only reads it.
- `trustpolicies.yaml` is its CRD, which mvmd's chart installs; `trust_policy_test.go` holds the CRD's schema and the Go type to the same fields, so a field changes in both.
- `AddToScheme` registers the types in a client's scheme.
