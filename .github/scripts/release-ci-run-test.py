#!/usr/bin/env python3
"""Runs release-ci-run.py against a gh that answers from files, one case per way a run is refused."""
import copy
import importlib.util
import json
import os
import subprocess
import sys
import tempfile

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "release-ci-run.py")
REPOSITORY = "owner/repo"
COMMIT = "a" * 40

# The stub answers the requests the script makes and refuses any other: a paginated one as
# gh api --paginate --slurp gives it, an array of pages.
STUB = """#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
assert args[0] == "api", args
with open(os.environ["GH_STUB"]) as f:
    answers = json.load(f)
if args[-1] not in answers:
    sys.exit("HTTP 404: " + args[-1])
print(json.dumps(answers[args[-1]]))
"""

RUNS = "repos/%s/actions/workflows/ci.yml/runs?head_sha=%s&per_page=100" % (REPOSITORY, COMMIT)


def jobs_path(run_id):
    return "repos/%s/actions/runs/%d/jobs?filter=latest&per_page=100" % (REPOSITORY, run_id)


def a_run(**changes):
    run = {"id": 1, "path": ".github/workflows/ci.yml", "head_sha": COMMIT, "event": "workflow_dispatch",
           "status": "completed", "conclusion": "success", "head_branch": "dev", "html_url": "url",
           "repository": {"full_name": REPOSITORY}, "head_repository": {"full_name": REPOSITORY}}
    run.update(changes)
    return run


JOBS = [{"name": n, "conclusion": "success"}
        for n in ("changes", "e2e (firecracker)", "kubernetes / kubernetes", "kubernetes / kubernetes-upgrade",
                  "kubernetes / host-upgrade", "ci-ok")]


def with_job(name, conclusion):
    jobs = copy.deepcopy(JOBS)
    for job in jobs:
        if job["name"] == name:
            job["conclusion"] = conclusion
    return jobs


def check(tmp, label, runs, jobs, passes, says, also=None):
    answers = {RUNS: [{"workflow_runs": runs}]}
    # Two pages, so that a job on the second page is read too.
    for run_id, of_run in jobs.items():
        answers[jobs_path(run_id)] = [{"jobs": of_run[:1]}, {"jobs": of_run[1:]}]
    answers.update(also or {})
    path = os.path.join(tmp, "answers.json")
    with open(path, "w") as f:
        json.dump(answers, f)
    env = dict(os.environ, PATH=tmp + os.pathsep + os.environ["PATH"], GH_STUB=path)
    out = subprocess.run([sys.executable, "-I", SCRIPT, REPOSITORY, COMMIT], env=env, capture_output=True, text=True)
    text = out.stdout + out.stderr
    if (out.returncode == 0) != passes or says not in text:
        print("release-ci-run-test: %s: exit %d, expected %s with %r:\n%s"
              % (label, out.returncode, "success" if passes else "failure", says, text), file=sys.stderr)
        return 1
    return 0


# The push cases: a run of dev that skipped jobs counts where each passed on the same tree.
sys.dont_write_bytecode = True
_spec = importlib.util.spec_from_file_location("ci_passed", os.path.join(os.path.dirname(SCRIPT), "ci-passed.py"))
ci_passed = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(ci_passed)
FULL = [{"name": n, "conclusion": "success", "steps": [{"name": s, "conclusion": "success"}
                                                       for s in ci_passed.REPO_STEPS]}
        for n in ci_passed.FULL_JOBS]
LEFT = ("go (host)", "kubernetes / host-upgrade")


def a_push(**changes):
    return a_run(event="push", created_at="2030-01-02T00:00:00Z", **changes)


def pushed(left=LEFT):
    return [j for j in FULL if j["name"] not in left] + [{"name": "go", "conclusion": "skipped"}]


def of_the_pull_request(tree):
    """The answers about the merged pull request whose run, of the tree given, passed every job."""
    own = "repos/" + REPOSITORY
    merge, base, parent, head = "d" * 40, "e" * 40, "b" * 40, "c" * 40
    run = a_run(id=9, event="pull_request", created_at="2030-01-01T12:00:00Z", referenced_workflows=[
        {"path": REPOSITORY + "/.github/workflows/plugins.yml@x", "ref": "refs/pull/7/merge", "sha": merge}])
    return {
        own + "/git/commits/" + COMMIT: {"tree": {"sha": "t1"}, "parents": [{"sha": parent}]},
        own + "/git/commits/" + merge: {"tree": {"sha": tree}, "parents": [{"sha": base}]},
        own + "/git/commits/" + parent: {"tree": {"sha": "t0"}, "parents": []},
        own + "/git/commits/" + base: {"tree": {"sha": "t0"}, "parents": []},
        own + "/commits/%s/pulls?per_page=100" % COMMIT: [[{
            "number": 7, "merged_at": "x", "head": {"sha": head, "repo": {"full_name": REPOSITORY}}}]],
        own + "/actions/workflows/ci.yml/runs?head_sha=%s&event=pull_request&per_page=100" % head:
            [{"workflow_runs": [run]}],
        jobs_path(9): [{"jobs": FULL}],
    }


def main():
    ok, bad = {1: FULL}, 0
    cases = [
        ("a passing dispatch", [a_run()], ok, True, "passed every job in run 1"),
        ("a passing push", [a_push()], ok, True, "passed every job in run 1"),
        ("a push that left out what passed on its tree", [a_push()], {1: pushed()}, True,
         "go (host) passed on the same tree in url", of_the_pull_request("t1")),
        ("a push that left out what passed on another tree", [a_push()], {1: pushed()}, False,
         "no job passed on its tree for go (host), kubernetes / host-upgrade", of_the_pull_request("t2")),
        ("a push of main that skipped jobs", [a_push(head_branch="main")], {1: pushed()}, False,
         "no job passed on its tree for go (host)", of_the_pull_request("t1")),
        ("a push that left a job out and an API that fails", [a_push()], {1: pushed()}, False, "failed: HTTP 404"),
        ("a push with a failed job", [a_push()], {1: with_job("ci-ok", "failure")}, False, "ci-ok (failure)"),
        ("a passing run after a failed one", [a_run(id=2, conclusion="failure"), a_run()], ok, True, "run 1 ("),
        ("no run", [], {}, False, "(0 run(s) read)"),
        ("another workflow", [a_run(path=".github/workflows/other.yml")], ok, False, "it ran .github/workflows/other.yml"),
        ("a fork's run", [a_run(head_repository={"full_name": "other/repo"})], ok, False, "its head_repository is other/repo"),
        ("a deleted fork's run", [a_run(head_repository=None)], ok, False, "its head_repository is None"),
        ("another commit", [a_run(head_sha="b" * 40)], ok, False, "it ran commit " + "b" * 40),
        ("a pull request's run", [a_run(event="pull_request")], ok, False, "its event is pull_request"),
        ("a failed run", [a_run(conclusion="failure")], ok, False, "conclusion failure"),
        ("a run still going", [a_run(status="in_progress", conclusion=None)], ok, False, "it is in_progress"),
        ("a skipped job", [a_run()], {1: with_job("e2e (firecracker)", "skipped")}, False, "e2e (firecracker) (skipped)"),
        ("a failed job of a passing run", [a_run()], {1: with_job("ci-ok", "failure")}, False, "ci-ok (failure)"),
        ("no kubernetes job", [a_run()], {1: [j for j in JOBS if not j["name"].startswith("kubernetes")]}, False,
         "it has no job kubernetes / kubernetes, kubernetes / kubernetes-upgrade, kubernetes / host-upgrade"),
        ("no upgrade job", [a_run()], {1: [j for j in JOBS if not j["name"].endswith("upgrade")]}, False,
         "it has no job kubernetes / kubernetes-upgrade, kubernetes / host-upgrade"),
        ("an API that fails", [a_run()], {}, False, "failed: HTTP 404"),
    ]
    with tempfile.TemporaryDirectory() as tmp:
        stub = os.path.join(tmp, "gh")
        with open(stub, "w") as f:
            f.write(STUB)
        os.chmod(stub, 0o755)
        for case in cases:
            bad += check(tmp, *case)
    print("release-ci-run-test: %d case(s), %d failed" % (len(cases), bad))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
