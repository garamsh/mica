# ADR 0100: A Node takes a registry credential only from its configuration or a named helper, and runs no cloud-specific credential service

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #988. sauce decided on 2026-12-12 that the project runs no external infrastructure and carries no vendor-specific code, and announced it on garamsh/discussions#9. This ADR records what that removes from the Node layout and the image. It supersedes [naru ADR 0029](../naru/adr/0029-aws-credentials-is-a-service-serving-the-instance-metadata-endpoint-to-micad.md) whole. It supersedes [naru ADR 0026](../naru/adr/0026-a-node-takes-registry-credentials-and-trust-as-configuration-an-ecr-credential-comes-from-iam-roles-anywhere-and-an-agent-pair-without-the-required-organization-is-set-aside.md) in the part that served one registry vendor: items 2, 5 and 6, item 4's AWS variables, item 10's `spec.aws`, and item 12's `--aws-*` flags. Neither body is edited.

## Context

- **What stays generic.** [ADR 0047](./0047-a-pull-reads-the-registry-credentials-and-ca-at-each-lookup-and-takes-a-credential-from-a-helper.md) gives micad three registry keys: `credentials_file`, `ca_file`, and `credential_helpers`, a map from a host to a `docker-credential-<name>`. naru ADR 0026 items 1, 3, 7, 8 and 11 give a Node `spec.registries`, the files init writes for it, the pinned root bundle and the redaction of a password. None of them names a vendor.
- **What served one vendor.** On top of that, naru ADR 0026 put two programs in the image, built from pinned commits: `docker-credential-ecr-login` and `aws_signing_helper`. The second is linked statically with cgo. naru ADR 0026 also added `spec.aws`, the four `--aws-*` flags of `mica gen node` and `gen host-profile`, and the `AWS` field of the host profile orch keeps. naru ADR 0029 added the `aws-credentials` service on `127.0.0.1:9911` and gave micad `AWS_EC2_METADATA_SERVICE_ENDPOINT` and `AWS_REGION`. It also made init follow the ECR helper's log into micad's lines.
- **Three of naru ADR 0029's mechanisms are general.** micad's `HOME` is `/run/naru/registry/home`, mode 0700 (item 4). A service may name `restartOnChange` (item 5) and `logFiles` (item 6). init implements all three for any service, and its tests do not name the AWS service.
- **Strict reading is already in place.** init reads `naru.yaml` with known fields only, and names an unknown field by its path. `lib/layout` reads a host profile with known fields only, and so does orch's store, which reads the profile through `lib/layout`.

## Decision

1. **The image carries no vendor credential program.** The packages `ecr-login` and `rolesanywhere` are deleted, with their pins. Neither the host initramfs nor the Node initramfs lists `/bin/docker-credential-ecr-login` or `/bin/aws_signing_helper`. The image directory loses `regtools/`: it held those two programs and a copy of the root bundle, and only the helper's test read the bundle. A release's SBOM no longer lists the two pins, and `naru-release` reads Go binaries from the naru package and the two initramfs archives only.
2. **`spec.aws` is gone, and a configuration that has it is refused.** init's `Spec` has no `aws` field, so `naru.yaml` with `spec.aws` fails to parse, and the error names the field `spec.aws`. The secret paths `.spec.aws.*` and the join check's `aws` row go with it. `lib/layout`'s `Node` and `HostProfile` have no `AWS` field. A host profile with `aws:` is refused when `mica` or orch reads it, and the error names the field `aws`. `mica gen node` and `gen host-profile` refuse each `--aws-*` flag as unknown. orch's `GET /v1/profile` no longer lists the field.
3. **No Node runs `aws-credentials`.** The layout writes no such service, no `AWSCredentialsPort`, and no AWS variable in micad's environment. micad's environment is `PATH=/bin:/run/bin` and `HOME=/run/naru/registry/home`. Nothing else in it changes.
4. **The general mechanisms stay as naru ADR 0029 items 4 to 6 state them.** init still makes micad's `HOME` with mode 0700, because a helper named in `spec.registries` may keep files there. A service of `naru.yaml` may still name `restartOnChange` and `logFiles`. The layout itself now writes neither: micad's service names no `logFiles`, and `lib/layout` has no field for them. init's description of the two keys moves from naru ADR 0029 to this ADR.
5. **A registry that wants a credential is given one in the form ADR 0047 states.** That is a `username` and `password` in `spec.registries`, or `helper: <name>` for a `docker-credential-<name>` that the operator puts on micad's `PATH`. A `spec.files` entry can put it in `/run/bin` (mode 0755). Any identity the helper needs is the operator's to provide. The project ships no helper of its own.

## Consequences

- The image is smaller by two programs of about 9.5 MB and 12 MB. `make image` and `make image-repro` build two fewer pinned inputs, and the image no longer needs a cgo-linked program.
- A Node or a stored configuration that still holds `spec.aws` no longer loads. That includes user-data `mica` wrote before this change and a revision init stored with it. The operator removes `spec.aws` and the `aws-credentials` service, and micad's two AWS variables, through the Node API. If the Node is not running, the operator writes the user-data again without them. The image's test user-data and the QEMU tests name none.
- A host profile in orch's store with an `aws` field no longer parses. Admitting a host from it is 409 and names `mica host profile set`, as for any stored profile that does not parse ([orch.md](https://github.com/garamsh/mica/blob/9caf3b139c2dfe5ea7ec8a470724c9e77bd52366/docs/architecture/naru/orch.md)), until an operator sets the profile again without the field. orch does not drop the field and read the rest, as it does for `apiClientCA` (naru ADR 0133) and the retired `guest` field (naru ADR 0140): #988 asks for a refusal that names the field, not a silent ignore.
- `restartOnChange` and `logFiles` keep their code and tests in init with no layout that writes them. They are configuration an operator may write by hand for a service of their own.
- The QEMU tests that ran the AWS helper are deleted: the helper's reading of hostd's pair, the ECR pull's log lines, the restart of `aws-credentials` on the signer's pair, and the boot of v0.1.0-dev.6 user-data with `spec.aws`. init's own tests still cover the watched-file restart and the log follower, with a service named for neither.
- The egress gateway's cloud credentials for Machines (#947, ADR 0084, PR #948) are a separate question and are not decided here.

## Signs the decision was wrong

- An operator needs a registry whose credential a `docker-credential-<name>` cannot produce from what the Node holds, and has to patch the image or the layout to get one. If so, the project needs a generic credential source in the layout, not a vendor's.
- Operators regularly put the same third-party helper into `/run/bin` through `spec.files` and hit the same problem with its identity. If so, the layout lacks a generic way to give a helper an identity, and ADR 0047's form is not enough on its own.
- Refusing a stored `aws` field strands a deployment whose operator cannot reach the Node API or orch to set it again. If so, a field that is gone should be dropped with a notice at load, as `apiClientCA` is, rather than refused.
