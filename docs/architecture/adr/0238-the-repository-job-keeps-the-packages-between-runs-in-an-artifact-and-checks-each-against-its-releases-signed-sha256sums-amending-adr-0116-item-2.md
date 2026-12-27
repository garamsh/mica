# ADR 0238: The repository job keeps the packages between runs in an artifact and checks each against its release's signed SHA256SUMS, amending ADR 0116 item 2

> Status: accepted
> Date: 2026-12-27

Append-only: once merged, the body below is not rewritten. A fact later found wrong is corrected in an appended note, not edited out; a revised decision is a new ADR that supersedes this one.

## Context

[ADR 0116](./0116-the-release-workflow-builds-the-signed-apt-and-dnf-repositories-of-every-release-that-is-not-a-pre-release-from-the-store-and-puts-them-under-apt-of-the-release-prefix-amending-adr-0095-item-5.md) item 2 reads every package of every release from the store on each run. In the run of `v0.4.0` reading took 22 minutes and the job reached its limit of 45 ([run 52024173190](https://github.com/garamsh/mica/actions/runs/52024173190), garamsh/mica#1454). A release's packages do not change once published.

Candidates weighed:

- **`actions/cache`.** GitHub's dependency caching reference states that a run cannot restore a cache created for another tag name. Each release runs on a tag of its own, so no release would read what the one before saved.
- **A workflow on the default branch that fills the cache.** A second workflow to keep in step with each release, reading the store on its own schedule.
- **An artifact that each run uploads and the next downloads** — chosen. An artifact of one run is readable from another.

## Decision

1. **The job takes each package from the artifact `repository-packages` of an earlier run of this repository, and reads from the store those it does not hold.** It uploads the packages it used as that artifact, kept 90 days.
2. **Nothing from the artifact is used unchecked.** Each release's `SHA256SUMS` is verified with its cosign bundle as signed by the release workflow at that release's tag, and a kept file is used only when its SHA-256 is the one the index and that `SHA256SUMS` list. Another file is downloaded.

## What this amends

- ADR 0116 item 2: the packages are read from the store, and checked against the index and `SHA256SUMS` as published.

## Consequences

- A run that follows another within 90 days downloads the packages of the releases added since. The first run, and one after 90 days without a run, downloads all of them.
- A missing, damaged or foreign artifact costs time and changes no repository.
- A release whose `SHA256SUMS` has no cosign signature of its tag fails the job.
- The artifact holds every package of every release, so its upload and download grow with the releases, and so does the runner's disk the job takes: the packages, the repositories built from them and, while it is fetched, the artifact's archive.

## Signs the decision was wrong

- A run that follows another downloads packages of earlier releases.
- Moving the artifact takes about as long as reading the store.
