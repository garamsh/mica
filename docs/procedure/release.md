# Release

How to tag a release: the number to give it, the run to read before the tag, the commands, and what the tag starts.

## Contents
- The number
- Before the tag
- The tag

## The number

A release is `v<high>.<mid>.<low>`.

- **low** is raised by most releases: a feature added, and a change to one part's compatibility that whoever uses it or a system connected to it has to follow. The release notes of such a low say what to change. In doubt, raise low.
- **mid** is raised only for a decisive and broad change of the product's direction or structure.
- **high** is raised when everything there was is rebuilt.

A number is released as `-dev.N`, then `-rc.N`, then without a suffix. A tag already pushed is never moved or changed.

The node agent and the shim work with any low of their own mid and with the mid before it, within one high (the release window, [ADR 0188](../architecture/adr/0188-programs-carry-their-release-the-node-agent-checks-the-shim-and-controller-within-one-minor-a-store-reads-the-previous-format-and-mica-checks-upgrades-and-suspends-a-rebooting-node.md)), so a change that breaks them against each other is not released as a low. One too small for a mid is split over two releases.

## Before the tag

`.github/workflows/release.yml` checks no tree itself. It refuses a tag unless a full run of `ci.yml` passed on the tag's commit: a run of this repository, started by `workflow_dispatch` or a push to `dev` or `main`, with every job of a full run passed, `ci-ok`, `kubernetes`, `kubernetes-upgrade` and `host-upgrade` among them (`.github/scripts/release-ci-run.py`). A dispatch runs every one itself. A push to `dev` may have left out a job that the merged pull request's run passed on the same tree, and then counts that run for it (`.github/scripts/ci-passed.py`). A pull request's run counts in no other way.

Merges that land while a run of `dev` is going are checked together, on the newest of them, so a commit between them has no full run and a tag on it is refused. Dispatch `ci` on a branch whose head is that commit, or tag a commit that has its run.

The `ci` run of the commit to be tagged must be green before the tag is pushed. A tag pushed earlier is not moved: once the run passes, re-run the failed `release` run.

- Dispatch on a branch whose head is that commit, `dev` here: `gh workflow run ci.yml --ref dev`.
- Find the run by the commit, and read that it passed: `gh run list --workflow ci.yml --event workflow_dispatch --commit <full commit>`, then `gh run view <run id>`.
- A run of an earlier commit does not cover a later one.

## The tag

Push the release's tag and the tags of the two libraries other repositories require together, all on that commit:

```
git tag <tag> <full commit>
git tag lib/runtimeapi/<tag> <full commit>
git tag lib/computerapi/<tag> <full commit>
git push origin <tag> lib/runtimeapi/<tag> lib/computerapi/<tag>
```

The push of `<tag>` starts `release.yml`, whose header comment says what it builds, signs and publishes.
