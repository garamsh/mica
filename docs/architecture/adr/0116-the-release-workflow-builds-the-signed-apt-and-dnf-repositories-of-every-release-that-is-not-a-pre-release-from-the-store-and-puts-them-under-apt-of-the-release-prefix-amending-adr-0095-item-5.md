# ADR 0116: the release workflow builds the signed apt and dnf repositories of every release that is not a pre-release from the store and puts them under `apt/` of the release prefix, amending ADR 0095 item 5

> Status: accepted
> Date: 2026-12-14

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

Raised as garamsh/mica#989. The issue names ADR 0093 as the one to amend; the text it means, "the signed apt and dnf repositories are built again, and put under `apt/` of the store, by #989", is [ADR 0095](./0095-a-release-is-put-in-the-projects-s3-compatible-release-store-and-read-from-dl-garam-sh-with-no-github-releases-or-pages-amending-adr-0080-item-11.md) item 5.

ADR 0095 took the repository jobs off the release path until the dedicated signing key (#952, ready: the key is in the environment `releases` as `PACKAGES_SIGNING_KEY`, and `https://dl.garam.sh/signing-key.asc` serves its public half) and the package signatures ([ADR 0106](./0106-every-package-file-of-a-release-is-signed-with-the-projects-openpgp-key-an-rpm-signature-in-each-rpm-a-detached-sig-beside-each-arch-package-and-sha256sums-asc-over-the-rest-amending-adr-0080-items-10-and-11.md)) existed. Hosts install a release's files by hand until a repository is served again. `packaging/repository.sh` builds an apt repository and a dnf repository from a directory of packages, and `make repository` runs it.

The store's key writes only under the release prefix (`mica/`) and cannot list or delete, so the repositories live at `<prefix>/apt/`, which the public address serves as `https://dl.garam.sh/mica/apt/`.

Candidates weighed:

- **Add each release's packages to the repositories of the earlier run.** The key cannot read the objects it wrote, and the earlier metadata is read at the public address only; keeping state between runs would make the repositories depend on what one run left.
- **Build the repositories from the packages of the one release.** A host that holds an older version could not go back, and a second release would drop the first from the repository.
- **Read every release that is not a pre-release back from the store and build the repositories whole** — chosen.

## Decision

1. **A `repository` job follows the `index` job** of the release workflow, in the environment `releases`, one run at a time across tags, for a tag with no `-` in it. A pre-release changes no repository.
2. **It reads the packages from the store as a user does.** `packaging/repository-inputs.sh` takes `<public address>/<prefix>/index.json`, and for each release that is not a pre-release fetches its `.deb` and `.rpm` files, checking each against the SHA-256 the index lists and against that release's `SHA256SUMS`. A file name two releases share, or no package at all, fails it.
3. **It builds the repositories whole with `make repository`** (`packaging/repository.sh`): the `.deb` files and the apt indexes signed as `InRelease` and `Release.gpg`, the `.rpm` files signed again with the key (the release's own signature, ADR 0106, is by the same key) and `repodata/` with `repomd.xml.asc`, the public key as `mica.asc` and `mica.gpg`, and the `.repo` and `.sources` files for `REPOSITORY_URL`, which is `<public address>/<prefix>/apt`. The signing key and its passphrase are the secrets `PACKAGES_SIGNING_KEY` and `PACKAGES_SIGNING_PASSPHRASE`.
4. **It puts them under `<prefix>/apt/`.** A package file is put once (immutable, a year's cache) and skipped when the public address serves it at the same size, since the key cannot list. The key and the indexes follow it with a cache of 60 s, and the file that makes each repository current, `deb/InRelease` and `rpm/repodata/repomd.xml` with its `.asc`, goes last. The store deletes nothing, so a file a later run no longer lists stays served.
5. **It checks what it put** from the public address with the repository's public key alone: `InRelease`, `Release.gpg` and `repomd.xml.asc`.
6. **The documents say `apt install` and `dnf install` again,** with the key's fingerprint compared with garam.sh's first. A pre-release is installed from its files, as before.

## Consequences

- A host installs and upgrades a release that is not a pre-release with its package manager and the key it compared once.
- A pre-release stays a set of files; a first release that is not a pre-release is the first to fill the repositories.
- Each run reads and checks every earlier release's packages, so its time and traffic grow with the releases, and the files a run skips are only those the store already serves.
- A run that stops between two puts leaves the previous `InRelease` or `repomd.xml` current, and the next run of the tag puts again.
- The repositories' `.rpm` files are signed a second time by the same key, so their bytes differ from the release's own files; each is checked against its own signature, and the release's `SHA256SUMS` still covers the files of the release.

## Signs the decision was wrong

- A run takes longer than the job's timeout because of the number of releases, so the repositories must be built from a state kept between runs.
- A host needs a repository for a pre-release.
- The store's key is given read and list, which makes the skip by the public address needless.
