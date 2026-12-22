# Release

How to tag a release: the run to read before the tag, the commands, and what the tag starts.

## Contents
- Before the tag
- The tag

## Before the tag

`.github/workflows/release.yml` runs `make ci` on the tag (its step `Check the tree`), which does not run the tests that need KVM, the end-to-end tests among them. A run of `ci.yml` started by `workflow_dispatch` runs every job, both `e2e` jobs included.

The `ci` dispatch of the commit to be tagged must be green, `e2e` included, before the tag is pushed.

- Dispatch on a branch whose head is that commit, `dev` here: `gh workflow run ci.yml --ref dev`.
- Find the run by the commit, and read that `ci-ok` and both `e2e` jobs passed, not skipped: `gh run list --workflow ci.yml --event workflow_dispatch --commit <full commit>`, then `gh run view <run id>`.
- A run of an earlier commit does not cover a later one.

## The tag

Push the release's tag and the runtime API library's tag together, both on that commit:

```
git tag <tag> <full commit>
git tag lib/runtimeapi/<tag> <full commit>
git push origin <tag> lib/runtimeapi/<tag>
```

The push of `<tag>` starts `release.yml`, whose header comment says what it builds, signs and publishes.
