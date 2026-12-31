#!/usr/bin/env python3
"""Runs release-ci-run.py against a gh that answers from files, one case per way a run is refused."""
import copy
import json
import os
import subprocess
import sys
import tempfile

SCRIPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "release-ci-run.py")
REPOSITORY = "owner/repo"
COMMIT = "a" * 40

# The stub answers the two requests the script makes and refuses any other, each answer as
# gh api --paginate --slurp gives it: an array of pages.
STUB = """#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
assert args[:3] == ["api", "--paginate", "--slurp"], args
with open(os.environ["GH_STUB"]) as f:
    answers = json.load(f)
if args[3] not in answers:
    sys.exit("HTTP 404: " + args[3])
print(json.dumps(answers[args[3]]))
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


def check(tmp, label, runs, jobs, passes, says):
    answers = {RUNS: [{"workflow_runs": runs}]}
    # Two pages, so that a job on the second page is read too.
    for run_id, of_run in jobs.items():
        answers[jobs_path(run_id)] = [{"jobs": of_run[:1]}, {"jobs": of_run[1:]}]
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


def main():
    ok, bad = {1: JOBS}, 0
    cases = [
        ("a passing dispatch", [a_run()], ok, True, "passed every job in run 1"),
        ("a passing push", [a_run(event="push")], ok, True, "passed every job in run 1"),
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
