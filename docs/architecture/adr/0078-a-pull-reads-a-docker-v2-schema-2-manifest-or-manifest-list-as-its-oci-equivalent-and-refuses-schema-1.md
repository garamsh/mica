# ADR 0078: A pull reads a Docker v2 schema 2 manifest or manifest list as its OCI equivalent, and refuses schema 1

> Status: accepted
> Date: 2026-12-11

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mvmd#855. A pull took only the OCI media types: a manifest or index of another type failed the pull, and so did a layer of a type other than OCI `tar`, `tar+gzip` or `tar+zstd` ([ADR 0007](./0007-the-node-image-cache-is-an-oci-image-layout-published-by-one-index-swap.md) §Pull image, steps 3 and 5). An image pushed by `docker push` carries Docker's image manifest v2 schema 2 media types, so a pull of it was refused: the issue reports naru#378's conformance image, pushed with docker, refused on aurora until it was pushed again with OCI media types.

containerd v2.4.3 reads these images by one function, `ConvertDockerMediaTypeToOCI` in `core/images/converter/default.go`, which maps seven Docker media types to OCI ones, one for one, and returns every other type unchanged. Its `core/images/mediatypes.go` defines Docker's schema 1 manifest type, `application/vnd.docker.distribution.manifest.v1+prettyjws`, and a Docker `tar.zstd` layer type, neither of which that function maps.

Candidates weighed:

- **Map each Docker v2 schema 2 media type to its OCI one in the Registry adapter** - chosen. The Registry port hands the use case OCI types only, so the use case, the Image Store and the converter's contract name no Docker type.
- **Teach the use case and the converter the Docker types.** Rejected: every place that branches on a media type would carry two names for one thing, and the converter's contract would change for no difference in what it does.
- **Accept schema 1 too.** Rejected: a schema 1 manifest lists its layers under `fsLayers`, a field the OCI manifest does not have, so reading it is a conversion of the manifest and not a renaming of its types; containerd v2.4.3 refuses it as well (`core/images/image.go`, "schema 1 not supported").

## Decision

1. **The Registry adapter reads seven Docker media types as OCI ones**, the mapping of containerd v2.4.3's `ConvertDockerMediaTypeToOCI`:
   - `application/vnd.docker.distribution.manifest.v2+json` as `application/vnd.oci.image.manifest.v1+json`
   - `application/vnd.docker.distribution.manifest.list.v2+json` as `application/vnd.oci.image.index.v1+json`
   - `application/vnd.docker.container.image.v1+json` as `application/vnd.oci.image.config.v1+json`
   - `application/vnd.docker.image.rootfs.diff.tar` as `application/vnd.oci.image.layer.v1.tar`
   - `application/vnd.docker.image.rootfs.diff.tar.gzip` as `application/vnd.oci.image.layer.v1.tar+gzip`
   - `application/vnd.docker.image.rootfs.foreign.diff.tar` as `application/vnd.oci.image.layer.nondistributable.v1.tar`
   - `application/vnd.docker.image.rootfs.foreign.diff.tar.gzip` as `application/vnd.oci.image.layer.nondistributable.v1.tar+gzip`
2. **A manifest's fetch accepts both forms**, and a platform manifest a list or index names is fetched as the media type the list gives it, so a registry serves it unchanged and its bytes are checked against the list's descriptor as before.
3. **Schema 1, and every type the mapping does not name, is refused as before.** A schema 1 manifest fails the pull at step 3 of ADR 0007's Pull image, and a layer of an unmapped type, the Docker `tar.zstd` one among them, at step 5.

This adds to steps 3 and 5 of ADR 0007's Pull image, which named the OCI forms only.

## Consequences

- An image pushed by `docker push` is pulled without being pushed again with OCI media types.
- What the image's digest names is unchanged: the pull is still by the digest of the Docker manifest or list, and the bytes checked are the registry's.
- The use case, the Image Store and the converter see OCI types only, so a Docker type reaches no code past the adapter.
- A Docker media type containerd adds later is refused until this mapping names it.

## Signs the decision was wrong

- A Docker v2 schema 2 image is refused, or converted wrongly, for a difference from its OCI equivalent that is more than its media types.
- Images with the Docker `tar.zstd` layer type, or with schema 1 manifests, are met often enough that their refusal stops ordinary pulls.
