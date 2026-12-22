# ADR 0190: the release pushes the Talos extension to `<prefix>/talos/mica-shim`, signs it by digest and lists it in the index, amending ADR 0178

> Status: accepted
> Date: 2026-12-20

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1280, found installing v0.1.0-dev.9 on the garam-dev bot nodes (aurora#1133). [ADR 0178](./0178-the-release-carries-the-install-bundle-at-the-tags-one-version-the-chart-the-manifests-and-the-talos-extension-as-assets-and-the-chart-and-two-images-signed-in-the-registry-amending-adr-0095-item-2.md) keeps the Talos extension an asset alone and names, among the signs it was wrong, a Talos consumer asking for the extension in a registry. A Talos installer or a schematic names an image reference, so an operator copied the tar into a registry by hand.

## Decision

1. **The `images` job pushes the extension's OCI image layout tar, as it is, to `<IMAGE_PREFIX>/talos/mica-shim:<version>`**, with skopeo (`oci-archive:` to `docker://`) and the credentials the job logged in with for the images. A tag already in the registry is not pushed again: its digest is read. `packaging/bundle/talos-image.sh` does it.
2. **It is signed by its digest with cosign, keyless, and verified, as the images and the chart are**, and the index entry's `images` lists it as `mica-shim-talos-extension`.
3. **The tar stays an asset** of the release, in SHA256SUMS and the index's `files`, as ADR 0178 item 1 says.

## Consequences

- An operator names `registry.garam.sh/mica/talos/mica-shim:<version>` in an installer or an image factory, with no copy.
- The `images` job needs skopeo, which it installs from the runner's distribution when the runner lacks it.
- The release signs and lists four images and the chart in place of two and the chart.

## Signs the decision was wrong

- The pushed manifest's digest differs from the one the tar's `index.json` names, so the registry's copy is not the asset.
- A second run of a tag pushes the extension again.
