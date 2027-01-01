#!/usr/bin/env python3
"""Finds the jobs of .github/workflows/ci.yml that a pull request's run already passed on the tree of
a commit, so that the run of dev does not run them again.

A run of a pull request checks the pull request merged with its base. Where the commit that reaches
dev has that same tree, a job that passed there has passed on this commit's files. A run counts when
all of this holds: it is this repository's ci.yml, run from a branch of this repository for a pull
request that is merged and holds the commit; it concluded success; it was started within a day before
the run that leaves its jobs out, as old as a result .github/workflows/daily.yml takes for current;
and the merge commit it tested has the commit's tree. That merge commit is read from the run's
referenced_workflows, which GitHub records and no step of the run writes. Anything missing, ambiguous
or unanswered counts nothing, and the job runs.

No action or tool covers this: the ones that skip a run compare the trees of runs of the same workflow
and event, or trust a cache or an artifact the run itself writes, and choose for a whole workflow.

ci.yml calls `select`, which reads the selection from the environment and writes it again, without what
passed, to GITHUB_OUTPUT and the runs it passed in to GITHUB_STEP_SUMMARY. release-ci-run.py imports
passed_on_tree to accept a run of dev that left jobs out. It reads the GitHub API through gh, which
takes its token from GH_TOKEN and needs contents, pull-requests and actions: read.

Usage: ci-passed.py select <owner/repository> <full commit>
"""
import datetime
import json
import os
import re
import subprocess
import sys

WORKFLOW = ".github/workflows/ci.yml"
MAX_AGE = datetime.timedelta(hours=24)

E2E_JOBS = tuple("e2e (%s, shard %d)" % (driver, shard)
                 for driver in ("firecracker", "cloud-hypervisor") for shard in range(3))
KUBERNETES_TESTS = ("kubernetes", "kubernetes-upgrade", "host-upgrade")
# Every job of a run that selects everything, by the name the API gives it. ci-passed-test.py compares
# it with the workflows.
FULL_JOBS = (
    ("changes", "go-cache", "guest-kernel", "ci-ok", "repo", "builder", "controller", "firecracker",
     "cloud-hypervisor", "plugins / plugins")
    + tuple("go (%s)" % g for g in ("controller", "daemon", "host", "mica", "shim-e2e", "lib", "tooling-other"))
    + ("rust (guest-agent)", "rust (converter)", "rust (drivers lib/initrd)")
    + ("initrd (guest-agent)", "initrd (converter)")
    + E2E_JOBS
    + tuple("kubernetes / %s" % t for t in KUBERNETES_TESTS)
)
# What a run of dev does whatever a pull request ran: it selects, fills the caches dev alone saves
# and reports.
NEVER_LEFT_OUT = ("changes", "go-cache", "guest-kernel", "ci-ok")
# The repo job runs each of these only where its filter matched, so it passed whole only where both ran.
REPO_STEPS = ("Check what reads the whole repository", "Run the shell tests")


def api(path, paginate=False):
    args = ["gh", "api"] + (["--paginate", "--slurp"] if paginate else []) + [path]
    out = subprocess.run(args, capture_output=True, text=True)
    if out.returncode != 0:
        raise RuntimeError("gh api %s failed: %s" % (path, out.stderr.strip()))
    return json.loads(out.stdout)


def when(stamp):
    return datetime.datetime.fromisoformat(stamp.replace("Z", "+00:00"))


def tested_commit(run, repository, number):
    """The merge commit of pull request number that the run took its workflows from, or None."""
    shas = {w["sha"] for w in run.get("referenced_workflows") or []
            if w.get("ref") == "refs/pull/%d/merge" % number
            and w["path"].startswith(repository + "/.github/workflows/")}
    return shas.pop() if len(shas) == 1 else None


def passed_on_tree(repository, commit, before):
    """Returns {job name: URL of the run it passed in} for the tree of commit, of runs started within
    MAX_AGE before the time before."""
    own = "repos/" + repository
    landed = api("%s/git/commits/%s" % (own, commit))
    passed = {}
    for pages in api("%s/commits/%s/pulls?per_page=100" % (own, commit), paginate=True):
        for pull in pages:
            if not pull.get("merged_at") or ((pull["head"].get("repo") or {}).get("full_name")) != repository:
                continue
            path = "%s/actions/workflows/ci.yml/runs?head_sha=%s&event=pull_request&per_page=100" % (own, pull["head"]["sha"])
            for page in api(path, paginate=True):
                for run in page["workflow_runs"]:
                    passed_in(run, repository, pull["number"], landed, before, passed)
    return passed


def passed_in(run, repository, number, landed, before, passed):
    """Adds to passed the jobs of the run that count for the landed commit."""
    own = "repos/" + repository
    if (run["path"] != WORKFLOW or run["event"] != "pull_request"
            or run["status"] != "completed" or run["conclusion"] != "success"):
        return
    if any((run.get(side) or {}).get("full_name") != repository for side in ("repository", "head_repository")):
        return
    if not datetime.timedelta(0) <= before - when(run["created_at"]) <= MAX_AGE:
        return
    sha = tested_commit(run, repository, number)
    if sha is None:
        return
    tested = api("%s/git/commits/%s" % (own, sha))
    if tested["tree"]["sha"] != landed["tree"]["sha"]:
        return
    for page in api("%s/actions/runs/%d/jobs?filter=latest&per_page=100" % (own, run["id"]), paginate=True):
        for job in page["jobs"]:
            if job["conclusion"] != "success" or job["name"] in NEVER_LEFT_OUT:
                continue
            if job["name"] == "repo" and not repo_job_whole(own, job, tested, landed):
                continue
            passed[job["name"]] = run["html_url"]


def repo_job_whole(own, job, tested, landed):
    """Whether the repo job ran both its parts, and compared .proto files with the same tree the run of
    dev would: the first parent's."""
    done = {s["name"] for s in job.get("steps") or [] if s["conclusion"] == "success"}
    if not all(step in done for step in REPO_STEPS):
        return False
    bases = [api("%s/git/commits/%s" % (own, c["parents"][0]["sha"]))["tree"]["sha"] for c in (tested, landed)]
    return bases[0] == bases[1]


def narrow(selected, passed):
    """Returns the selection without what passed, as ci.yml's outputs, and the jobs left out."""
    out, left = {}, []

    def leave(name):
        if name in passed:
            left.append(name)
            return True
        return False

    out["go"] = [g for g in selected["go"] if not leave("go (%s)" % g["name"])]
    out["rust"] = [g for g in selected["rust"] if not leave("rust (%s)" % g["ws"])]
    for output, job in (("envtest", "controller"), ("builder", "builder"), ("firecracker", "firecracker"),
                        ("cloud-hypervisor", "cloud-hypervisor"), ("plugins", "plugins / plugins")):
        out[output] = selected[output] and not leave(job)
    repo = (selected["repo"] or selected["scripts"]) and leave("repo")
    out["repo"] = selected["repo"] and not repo
    out["scripts"] = selected["scripts"] and not repo
    # The shards are one job to the run: ci-ok reads from all of them that every test ran.
    e2e = selected["e2e"] and all(name in passed for name in E2E_JOBS)
    if e2e:
        left.extend(E2E_JOBS)
    out["e2e"] = selected["e2e"] and not e2e
    tests = [t for t in KUBERNETES_TESTS if selected["kubernetes"] and not leave("kubernetes / " + t)]
    out["kubernetes"] = bool(tests)
    out["kubernetes-tests"] = tests
    # The shards boot the initrds the initrd job of their own run uploads.
    out["initrd"] = selected["initrd"] if out["e2e"] else [
        g for g in selected["initrd"] if not leave("initrd (%s)" % g["name"])]
    return out, left


def select(repository, commit):
    env = os.environ
    selected = {key: json.loads(env[key.upper()]) for key in ("go", "rust", "initrd")}
    for key in ("repo", "scripts", "envtest", "builder", "firecracker", "cloud-hypervisor", "e2e",
                "kubernetes", "plugins"):
        selected[key] = env[key.upper().replace("-", "_")] == "true"
    passed = passed_on_tree(repository, commit, datetime.datetime.now(datetime.timezone.utc))
    out, left = narrow(selected, passed)
    lines = ["%s=%s" % (key, json.dumps(value, separators=(",", ":"))) for key, value in out.items()]
    summary = ["### Left out: passed on the same tree", ""]
    summary += ["- `%s` in %s" % (name, passed[name]) for name in left] or ["Nothing: every selected job runs."]
    # Written at the end and at once, so that a failure on the way leaves the selection as it was.
    for name, text in (("GITHUB_STEP_SUMMARY", summary), ("GITHUB_OUTPUT", lines)):
        with open(env[name], "a") as f:
            f.write("\n".join(text) + "\n")
    print("\n".join(summary + lines))


def main(argv):
    if (len(argv) != 3 or argv[0] != "select" or not re.fullmatch(r"[\w.-]+/[\w.-]+", argv[1])
            or not re.fullmatch(r"[0-9a-f]{40}", argv[2])):
        print("usage: ci-passed.py select <owner/repository> <full commit>", file=sys.stderr)
        sys.exit(2)
    try:
        select(argv[1], argv[2])
    except Exception as e:  # whatever went wrong, every selected job runs
        print("::warning::ci-passed: every selected job runs: %s: %s" % (type(e).__name__, e))


if __name__ == "__main__":
    main(sys.argv[1:])
