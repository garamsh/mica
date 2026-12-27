#!/usr/bin/env bash
# repository-kept.sh puts into <dest> the packages an earlier run of the repository job kept as the
# artifact repository-packages (ADR 0238): the newest that has not expired and that a run of this
# repository, not of a fork, uploaded.
#
#   repository-kept.sh <dest>
#
# GITHUB_REPOSITORY and GH_TOKEN, which may read the repository's actions, are the environment.
# Nothing it finds is trusted: repository-inputs.sh checks each file before use. So no artifact, or
# one that cannot be listed or read, leaves <dest> with less and is no failure.
set -euo pipefail

if [ "$#" -ne 1 ]; then
  echo "usage: repository-kept.sh <dest>" >&2
  exit 2
fi
dest=$1
: "${GITHUB_REPOSITORY:?repository-kept: GITHUB_REPOSITORY is not set}"
mkdir -p "$dest"
name=repository-packages

if ! run=$(gh api "repos/$GITHUB_REPOSITORY/actions/artifacts?name=$name&per_page=100" |
  jq -r '[.artifacts[] | select((.expired | not) and .workflow_run.head_repository_id == .workflow_run.repository_id)]
         | max_by(.created_at) | .workflow_run.id // empty'); then
  echo "::warning::repository-kept: the artifacts cannot be listed; every package is downloaded" >&2
  exit 0
fi
if [ -z "$run" ]; then
  echo "repository-kept: no earlier run kept packages; every package is downloaded" >&2
  exit 0
fi
if ! gh run download "$run" --repo "$GITHUB_REPOSITORY" --name "$name" --dir "$dest"; then
  echo "::warning::repository-kept: the packages run $run kept cannot be read; what is missing is downloaded" >&2
  exit 0
fi
echo "repository-kept: read the packages run $run kept" >&2
