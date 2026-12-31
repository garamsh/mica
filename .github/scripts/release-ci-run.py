#!/usr/bin/env python3
"""Passes when a full run of .github/workflows/ci.yml already passed on the commit, and fails otherwise.

release.yml calls it instead of running the checks of the tree again. A run counts when all of this
holds: it is this repository's ci.yml, run from this repository on exactly the commit; its event is
workflow_dispatch or push, which select every job (a pull_request run checks a merge commit, not the
commit it is listed under); it concluded success; and every job of it concluded success, none
skipped, ci-ok and the three jobs of kubernetes.yml among them.

It prints the run it accepts, or why each run of the commit was refused. It reads the GitHub API
through gh, which takes its token from GH_TOKEN and needs actions: read.

Usage: release-ci-run.py <owner/repository> <full commit>
"""
import json
import re
import subprocess
import sys

WORKFLOW = ".github/workflows/ci.yml"
EVENTS = ("workflow_dispatch", "push")
REQUIRED_JOBS = ("ci-ok", "kubernetes / kubernetes", "kubernetes / kubernetes-upgrade", "kubernetes / host-upgrade")


def fail(msg):
    print("release-ci-run: " + msg, file=sys.stderr)
    sys.exit(1)


def pages(path, key):
    """Returns the items under key of every page of the API's answer to path."""
    out = subprocess.run(["gh", "api", "--paginate", "--slurp", path], capture_output=True, text=True)
    if out.returncode != 0:
        fail("gh api %s failed: %s" % (path, out.stderr.strip()))
    return [item for page in json.loads(out.stdout) for item in page[key]]


def refusal(run, repository, commit):
    """Returns why the run does not count, or None when it does."""
    if run["path"] != WORKFLOW:
        return "it ran %s, not %s" % (run["path"], WORKFLOW)
    for side in ("repository", "head_repository"):
        name = (run.get(side) or {}).get("full_name")
        if name != repository:
            return "its %s is %s, not %s" % (side, name, repository)
    if run["head_sha"] != commit:
        return "it ran commit %s" % run["head_sha"]
    if run["event"] not in EVENTS:
        return "its event is %s, not %s" % (run["event"], " or ".join(EVENTS))
    if run["status"] != "completed" or run["conclusion"] != "success":
        return "it is %s, conclusion %s" % (run["status"], run["conclusion"])
    # The latest attempt's jobs, which carry over the ones a re-run did not run again.
    jobs = pages("repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100" % (repository, run["id"]), "jobs")
    bad = sorted("%s (%s)" % (j["name"], j["conclusion"]) for j in jobs if j["conclusion"] != "success")
    if bad:
        return "not every job passed: " + ", ".join(bad)
    missing = [name for name in REQUIRED_JOBS if name not in [j["name"] for j in jobs]]
    if missing:
        return "it has no job " + ", ".join(missing)
    return None


def main(argv):
    if len(argv) != 2 or not re.fullmatch(r"[\w.-]+/[\w.-]+", argv[0]) or not re.fullmatch(r"[0-9a-f]{40}", argv[1]):
        fail("usage: release-ci-run.py <owner/repository> <full commit>")
    repository, commit = argv
    runs = pages("repos/%s/actions/workflows/ci.yml/runs?head_sha=%s&per_page=100" % (repository, commit), "workflow_runs")
    refused = []
    for run in runs:
        why = refusal(run, repository, commit)
        if why is None:
            print("release-ci-run: %s passed every job in run %d (%s on %s): %s"
                  % (commit, run["id"], run["event"], run["head_branch"], run["html_url"]))
            return
        refused.append("  run %d: %s" % (run["id"], why))
    for line in refused:
        print(line, file=sys.stderr)
    fail("no full run of %s passed on %s (%d run(s) read). Run it on a branch whose head is that commit "
         "(gh workflow run ci.yml --ref <branch>), wait for it to pass, and run this release again"
         % (WORKFLOW, commit, len(runs)))


if __name__ == "__main__":
    main(sys.argv[1:])
