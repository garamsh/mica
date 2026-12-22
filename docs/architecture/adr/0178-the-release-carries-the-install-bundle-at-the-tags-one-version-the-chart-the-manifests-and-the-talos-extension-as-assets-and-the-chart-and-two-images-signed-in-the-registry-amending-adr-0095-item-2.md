# ADR 0178: the release carries the install bundle at the tag's one version, the chart, the manifests and the Talos extension as assets and the chart and two images signed in the registry, amending ADR 0095 item 2

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#1114. [ADR 0120](./0120-we-run-no-default-bot-cluster-a-workspace-runs-on-the-users-desktop-or-on-a-cluster-the-user-runs-and-connects-to-garam-with-one-install-bundle-amending-adr-0118.md) items 4 and 6 make an install bundle of a Helm chart `micad`, the same objects as plain manifests, the Talos system extension and the images the chart names, every part at the release's version. `make manifests` and the chart exist (#1231), but the release workflow built none of them: its 37 assets held no chart and no manifests, the Talos extension was built by `make packages` and left behind, and no image the chart names (`mica-node`, `mica-controller`) was built anywhere, so the chart could not be installed. The gateway's image is sluice's release ([ADR 0151](./0151-the-egress-gateway-is-sluice-a-program-of-another-repository-mica-pins-one-sluice-release-by-the-tag-of-its-modules-and-mica-hostd-depends-on-its-package-superseding-adr-0124-items-4-to-6.md)), which sluice's workflow pushes; the chart pins it in `gateway.image.tag`.

Candidates weighed for the images: building them as release assets (OCI layout tars), which the release's SHA256SUMS would cover but no cluster can pull from a file; pushing them from the build job, before the release's files are signed and published; pushing them after the files are published, in a job of their own.

## Decision

1. **Three files join the release's assets, 40 in all:** `mica-chart-<tag>.tgz`, the chart packaged at the tag's version, `mica-manifests-<tag>.yaml`, the same objects rendered by `make manifests`, and `mica-shim-talos-extension-<tag>-linux-amd64.oci.tar`, the Talos system extension of ADR 0154 item 5. SHA256SUMS lists them, `index.json` lists them as files, and they are signed and attested as the other assets are. `make bundle` builds them.
2. **One tag gives the chart's `version`, its `appVersion` and its images' tag.** The chart in the repository keeps `0.0.0-dev`; the build overrides it (`helm package --version --app-version`), and an image's tag left empty in the values is the appVersion. `packaging/bundle/check.sh` fails the build unless the packaged chart and the rendered manifests name the tag, and the registry the release pushes to.
3. **Two images are built from the release's own packages:** `mica-node`, which holds `mica-node` and what the packages `micad`, `mica-guest` and the two VMM packages install (extracted, at their paths, so a handler's configuration names one set of paths on a desktop and in a cluster), and `mica-controller`. `packaging/bundle/` holds their Dockerfiles, on the pinned Ubuntu base and archive snapshot of `image/builder/Dockerfile`, and `images.sh`, which builds them with `SOURCE_DATE_EPOCH` of the commit and `rewrite-timestamp`, so one commit gives one digest. A gateway image is not built.
4. **An `images` job pushes them after the files are published**, to `IMAGE_PREFIX` (default `registry.garam.sh/mica`), and the chart as an OCI chart to `CHART_REPOSITORY` (default `<IMAGE_PREFIX>/charts`), the same `.tgz` as the asset. The registry, its prefix and the secrets `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` of the environment `releases` are settings and no step names a vendor. A tag's image or chart that is in the registry is not built or pushed again; its digest is read.
5. **Each image and the chart is signed by its digest with cosign, keyless**, through this workflow's OIDC identity as SHA256SUMS is (ADR 0095 item 2), and the job verifies each signature before it ends.
6. **The index entry of the tag carries `images`**: the name, reference and digest of each image and of the chart, which the `index` job reads from the `images` job. `release-index.sh` keeps an identical entry and refuses a differing one, as it does for files.
7. **`make release-bundle VERSION=<tag>` runs the build side on one machine and publishes nothing**: it builds the three files, checks them, writes SHA256SUMS and prints the index entry; with `BUNDLE_PACKAGES=<a directory of .deb files>` it builds the images as OCI layout tars too. `packaging/bundle/bundle-test.sh` runs it in `make test`.

## Consequences

- A cluster operator installs one tag: `helm install` of the OCI chart or the asset, or `kubectl apply` of the manifests, pulls images that are signed by the workflow that built the files.
- A release publishes images only after its files are published, so a release that failed leaves none, and a run that stopped between the push and the signature is repaired by running the tag again.
- The `index` job waits for `images`, so a failed push leaves the files published and the tag without an index entry until the tag is run again.
- The image build reaches Ubuntu's snapshot service, as `image/builder` does; a release now needs it and the registry.
- ADR 0090 item 7 and ADR 0106 and ADR 0095 count 37 assets; the count is 40 from this ADR on, and 53 files with the signatures.

## Signs the decision was wrong

- A second run of a tag differs in an image's digest from the first, or `images.json` of two machines differ: the images are not reproducible and the idempotence of item 4 rests on the registry alone.
- An operator needs an image the chart names that is not among the two, or the gateway's pin falls behind sluice's release often enough that the release should build it.
- A Talos or desktop consumer asks for the extension in a registry: it is an asset only.
