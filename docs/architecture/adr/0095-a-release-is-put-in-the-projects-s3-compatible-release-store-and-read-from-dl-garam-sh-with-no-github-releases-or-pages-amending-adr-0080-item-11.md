# ADR 0095: A release is put in the project's S3-compatible release store and read from dl.garam.sh, with no GitHub Releases or Pages, amending ADR 0080 item 11

> Status: accepted
> Date: 2026-12-12

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

Drafted for #953. The decision to publish at garam.sh is garamsh/discussions#9 (decision 3); where and with what credential is garamsh/garam#2486, and the store is Ian's (aurora#1079, garam#2554).

## Context

- **A release lived at GitHub.** The release workflow's `publish` job made a GitHub Release of the assets, its `repository` job read the earlier releases from GitHub to build signed apt and dnf repositories, and its `pages` job served them from GitHub Pages ([ADR 0080](./0080-micad-and-the-host-daemons-ship-as-deb-and-rpm-packages-built-with-nfpm-run-as-systemd-units-in-mica-slice-behind-the-host-check-with-the-supervisors-outside-every-unit.md) item 11). `SOURCES` in `mica-guest` and `docs/operations/install.md` named GitHub's addresses.
- **The project's files are published from its own cluster.** sauce decided (garam#2486) that release files are served from the home cluster, on no external infrastructure, and that the location may change later, so the workflow takes its location and credential as settings and carries no code of one vendor. The store is an S3-compatible API (RustFS on aurora): endpoint `https://releases-s3.garam.sh`, bucket `releases`, path-style addressing, the prefix `mica/` only, with a write-only key that is a secret of the GitHub environment `releases`, which only `v*` tags may use. The store never deletes a file. Anyone reads `https://dl.garam.sh/mica/<version>/<file>` and `https://dl.garam.sh/mica/index.json`.
- **The signing key of the repositories is not ready.** The dedicated key is #952 and the package signatures are #967; the apt repository's place on the store, `apt/`, is a later issue (#989).

## Decision

**A release is put in the release store by the release workflow, with a generic S3 client and a write-only key, and read from the store's public address; GitHub Releases and GitHub Pages are no longer on the release path, and the workflow builds no apt or dnf repository.**

1. **Settings, not literals.** The endpoint, bucket, prefix, region and public address are the workflow's `RELEASES_ENDPOINT`, `RELEASES_BUCKET`, `RELEASES_PREFIX`, `RELEASES_REGION` and `RELEASES_PUBLIC_URL`, repository or environment variables with the values above standing when a variable is unset. The key pair is the secrets `RELEASES_ACCESS_KEY_ID` and `RELEASES_SECRET_ACCESS_KEY` of the environment `releases`; they are named here as the store's operator creates them (garam#2554 may rename them, and this ADR is then amended). The upload runs only the S3 operation `PutObject`, which is all the key needs (it has no read, list or delete), through the S3 client the runner image carries (`aws`), pointed at the endpoint, so another S3-compatible store is a change of settings. `make release` gets the same address, as `RELEASES_URL`, for the guest package's `SOURCES`.
2. **A release is `<prefix>/<tag>/<file>`** for each of the 37 assets, `SHA256SUMS` and `SHA256SUMS.sigstore.json`. The version in the path is the tag, with its `v`. The cosign signature and the build provenance attestation are made as before; the attestation is still stored with the repository in GitHub, and the signature's certificate names the workflow's identity, so `cosign verify-blob` needs no GitHub file.
3. **A tag publishes once.** The run reads `SHA256SUMS` of the tag at the public address: a missing one is a first publication, an identical one means nothing is uploaded, signed or attested again, and a differing one fails. `SHA256SUMS` is the last file put, so one that exists means the release is whole. A run that stopped before it left no published release, and the next run puts every file again. The store keeps no file deleted, so a published tag is corrected by a new tag.
4. **The index is `<prefix>/index.json`**, `{"releases": [{"version", "prerelease", "commit", "files": [{"name", "size", "sha256"}]}]}`, newest first. The `index` job, which waits for the `publish` job and runs one at a time across tags (a concurrency group of its own), reads it from the public address `<public address>/<prefix>/index.json` (a 404 is empty), runs `packaging/release-index.sh`, which adds the tag and keeps an identical entry or fails on a differing one, and puts it back with `PutObject`. It then reads the published index at the public address and checks it names the tag. The server keeps no index of its own.
5. **No repository on the release path.** The `repository` and `pages` jobs and the secrets `PACKAGES_SIGNING_KEY` and `PACKAGES_SIGNING_PASSPHRASE` are gone from `release.yml`. `packaging/repository.sh` and `make repository` stay, with `REPOSITORY_URL` given by the caller. The signed apt and dnf repositories are built again, and put under `apt/` of the store, by the issue #989, which needs the dedicated key (#952) and the package signatures (#967). Until then a host installs the files of a release as `docs/operations/install.md` says.

## Options considered

- **The upload service with an OIDC token (`PUT /upload/...`, audience `https://dl.garam.sh`).** It was the first design of #953; the store has no such service, and the S3 API with a key kept in an environment gives the same limit (only a `v*` tag writes) with the credential held by GitHub.
- **A GitHub Release kept as a mirror.** The user's install path would not depend on it, but GitHub would hold a second copy of every release and the two could differ; #953 asks for GitHub Releases off the path.
- **Reading the index with `GetObject`.** It would read the object it overwrites with no cache between, but the key is write-only (Ian), and giving it read only for the index is a wider key than the upload needs.
- **A vendor's own action or SDK for one store.** Rejected by the decision of garam#2486: the code names no vendor. The `aws` command is the S3 client the runner image carries and is used only for its generic S3 operations against the configured endpoint; any S3 client replaces it.

## Consequences

- A host takes a release's files from `dl.garam.sh`; no step of installing, verifying or upgrading goes to GitHub. The apt and dnf installs and the "go back from the repository" of ADR 0080 are gone until #989; the previous release's files stay at their paths, so going back is installing them.
- The first publication needs the environment `releases` with its two secrets and a deployment rule for `v*` tags, which is the store operator's; without the secrets the upload step fails with the names it lacks.
- The index job is a second step after the files: a failure between them leaves a published release the index does not list, and the next run of the tag (identical, so it uploads nothing) puts the index again.
- ADR 0080 item 11's text stands as the record of the repositories; its `repository` and `pages` jobs no longer exist.

## Signs the decision was wrong

- A cache in front of the public address serves an older `index.json` than the last put: the next run would drop a release from the index. The runs are serialised, so only a cache that outlives a run does this; the read-back check names the tag it just put, and a missing one fails the job.
- A key that cannot overwrite `index.json` (the store allows a put over an object): the `index` job fails at its put.
- A release whose files were put and whose `SHA256SUMS` was not, found at the public address by a user: the order of the puts was not what the store did.
- A second store address for the same releases, or a vendor's name in the workflow, which this ADR keeps out.

## Errata

- 2026-12-12. The decision stands. The Decision names the S3 upload endpoint `https://releases-s3.garam.sh`; the host name chosen on [garamsh/garam#2554](https://github.com/garamsh/garam/issues/2554) is `https://s3.garam.sh`, and the workflow's `RELEASES_ENDPOINT` default is that. The public download address `https://dl.garam.sh`, the bucket, the prefix, the secret names and the environment are unchanged.
