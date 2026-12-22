# ADR 0182: A default plugin is published at `<prefix>/<Feature id>` under one prefix for every release, `registry.garam.sh/mvmd/plugins`, amending ADR 0122 item 14

> Status: accepted
> Date: 2026-12-19

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0122](./0122-a-workspace-plugin-is-a-signed-erofs-extension-layer-hot-plugged-as-a-read-only-disk-and-merged-over-usr-opt-and-etc-by-the-guest-agent-chosen-by-an-annotation-on-the-sandbox-amending-adr-0118.md) item 14 has every release publish the default plugins "under its registry" and leaves the repository of each unnamed; [ADR 0124](./0124-the-first-version-of-mvmd-is-for-clusters-a-desktop-bot-runs-in-garams-os-sandbox-and-takes-only-the-egress-gateway-from-mvmd-run-on-its-own-with-a-unix-socket-per-workspace.md) makes them six: `node`, `python`, `go`, `rust`, `docker` and `display`. garam keeps its list of the defaults by Feature id and reads each one's tags and config blobs from the registry itself (garamsh/garam#3002, garam's `lib/pluginregistry`, whose `Default.Repository(prefix)` joins a prefix and the id), so it needs each default's repository to follow from the id alone, under a prefix it takes as configuration (garamsh/mvmd#1174). The release already publishes its images under `IMAGE_PREFIX`, by default `registry.garam.sh/mvmd` ([ADR 0178](./0178-the-release-carries-the-install-bundle-at-the-tags-one-version-the-chart-the-manifests-and-the-talos-extension-as-assets-and-the-chart-and-two-images-signed-in-the-registry-amending-adr-0095-item-2.md) item 4).

## Decision

1. **A default plugin's repository is `<prefix>/<Feature id>`**, such as `registry.garam.sh/mvmd/plugins/node`, and each build of it is the tag `lib/plugin`'s `Tag` names, `<version>-<os ID>-<VERSION_ID>-<architecture>` (ADR 0122 item 5). The plugins baked into the template image, `docker` and `display`, are published there too, so a caller lists them like the others and shows them as included.
2. **The prefix is the same for every release**: `registry.garam.sh/mvmd/plugins`, the default `IMAGE_PREFIX` and `plugins`. The release's setting `PLUGIN_PREFIX` replaces it, as `IMAGE_PREFIX` replaces the images'; a release names no other path. `lib/plugin` carries it as `DefaultRepositoryPrefix` and builds a repository with `Repository(prefix, featureID)`.
3. **A caller takes the prefix as configuration** and builds each default's repository from it and the id; no repository is written in code. Everything else ADR 0122 item 14 decides stands.

## Consequences

- garam's list of defaults needs one setting, the prefix, and no list of repositories; a registry moved by `PLUGIN_PREFIX` is followed by changing that setting.
- The release that builds and publishes the defaults (garamsh/mvmd#1128) pushes each to `Repository(prefix, id)` with the tag `Tag` names.

## Signs the decision was wrong

- A default needs a repository of its own outside the prefix, such as a Feature whose id is taken by another repository under it, and the list has to carry repositories after all.
