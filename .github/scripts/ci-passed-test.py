#!/usr/bin/env python3
"""Runs ci-passed.py against a gh that answers from files: one case per reason a run counts nothing,
per job that ran only in part and per rule of what is left out, and the comparison of its job list
with the workflows."""
import copy
import datetime
import json
import os
import re
import subprocess
import sys
import tempfile

HERE = os.path.dirname(os.path.abspath(__file__))
SCRIPT = os.path.join(HERE, "ci-passed.py")
REPOSITORY = "owner/repo"
COMMIT, PARENT, HEAD, MERGE, BASE = ("a" * 40, "b" * 40, "c" * 40, "d" * 40, "e" * 40)
OWN = "repos/" + REPOSITORY

STUB = """#!/usr/bin/env python3
import json, os, sys
args = sys.argv[1:]
assert args[0] == "api", args
paginate = args[1:3] == ["--paginate", "--slurp"]
with open(os.environ["GH_STUB"]) as f:
    answers = json.load(f)
if args[-1] not in answers:
    sys.exit("HTTP 404: " + args[-1])
print(json.dumps([answers[args[-1]]] if paginate else answers[args[-1]]))
"""

NOW = datetime.datetime.now(datetime.timezone.utc)
STEPS = [{"name": "Check what reads the whole repository", "conclusion": "success"},
         {"name": "Run the shell tests", "conclusion": "success"}]
SELECTED = {
    "GO": json.dumps([{"name": "daemon"}, {"name": "host"}]),
    "RUST": json.dumps([{"name": "guest-agent", "ws": "guest-agent"}, {"name": "drivers", "ws": "drivers lib/initrd"}]),
    "INITRD": json.dumps([{"name": "guest-agent"}, {"name": "converter"}]),
    **{key: "true" for key in ("REPO", "SCRIPTS", "ENVTEST", "BUILDER", "FIRECRACKER", "CLOUD_HYPERVISOR", "E2E",
                               "KUBERNETES", "PLUGINS")},
}
E2E = ["e2e (%s, shard %d)" % (d, s) for d in ("firecracker", "cloud-hypervisor") for s in range(3)]
EVERY = (["changes", "guest-kernel", "ci-ok", "go (daemon)", "go (host)", "rust (guest-agent)",
          "rust (drivers lib/initrd)", "initrd (guest-agent)", "initrd (converter)", "repo", "controller", "builder",
          "firecracker", "cloud-hypervisor", "plugins / plugins", "kubernetes / kubernetes",
          "kubernetes / kubernetes-upgrade", "kubernetes / host-upgrade"] + E2E)


def jobs(names, steps=STEPS, conclusion="success"):
    return {"jobs": [{"name": n, "conclusion": conclusion, "steps": steps if n == "repo" else []} for n in names]}


def a_run(**changes):
    run = {"id": 1, "path": ".github/workflows/ci.yml", "event": "pull_request", "status": "completed",
           "conclusion": "success", "html_url": "url-1",
           "created_at": (NOW - datetime.timedelta(hours=1)).strftime("%Y-%m-%dT%H:%M:%SZ"),
           "repository": {"full_name": REPOSITORY}, "head_repository": {"full_name": REPOSITORY},
           "referenced_workflows": [{"path": REPOSITORY + "/.github/workflows/plugins.yml@" + MERGE,
                                     "ref": "refs/pull/7/merge", "sha": MERGE}]}
    run.update(changes)
    return run


def commit(tree, parent):
    return {"tree": {"sha": tree}, "parents": [{"sha": parent}]}


def answers(runs=None, ran=None, tree="t1", base_tree="t0", pull=None):
    the_pull = {"number": 7, "merged_at": "2000-01-01T00:00:00Z",
                "head": {"sha": HEAD, "repo": {"full_name": REPOSITORY}}}
    the_pull.update(pull or {})
    out = {
        "%s/git/commits/%s" % (OWN, COMMIT): commit("t1", PARENT),
        "%s/git/commits/%s" % (OWN, MERGE): commit(tree, BASE),
        "%s/git/commits/%s" % (OWN, PARENT): commit("t0", "0" * 40),
        "%s/git/commits/%s" % (OWN, BASE): commit(base_tree, "0" * 40),
        "%s/commits/%s/pulls?per_page=100" % (OWN, COMMIT): [the_pull],
        "%s/actions/workflows/ci.yml/runs?head_sha=%s&event=pull_request&per_page=100" % (OWN, HEAD):
            {"workflow_runs": [a_run()] if runs is None else runs},
    }
    for run_id, of_run in ({1: jobs(EVERY)} if ran is None else ran).items():
        out["%s/actions/runs/%d/jobs?filter=latest&per_page=100" % (OWN, run_id)] = of_run
    return out


def select(tmp, given):
    """The outputs the script writes for the selection, as {key: value}, empty where it writes none."""
    path = os.path.join(tmp, "answers.json")
    with open(path, "w") as f:
        json.dump(given, f)
    output, summary = os.path.join(tmp, "output"), os.path.join(tmp, "summary")
    for name in (output, summary):
        open(name, "w").close()
    env = dict(os.environ, **SELECTED, PATH=tmp + os.pathsep + os.environ["PATH"], GH_STUB=path,
               GITHUB_OUTPUT=output, GITHUB_STEP_SUMMARY=summary)
    out = subprocess.run([sys.executable, "-I", SCRIPT, "select", REPOSITORY, COMMIT], env=env,
                         capture_output=True, text=True)
    if out.returncode != 0:
        raise AssertionError(out.stdout + out.stderr)
    with open(output) as f:
        return {k: json.loads(v) for k, v in (line.split("=", 1) for line in f.read().splitlines())}


def names(entries, key="name"):
    return [e[key] for e in entries]


def everything_runs(out):
    return not out or (names(out["go"]) == ["daemon", "host"] and out["repo"] and out["e2e"] and out["plugins"])


def nothing_runs(out):
    return (out["go"] == [] and out["rust"] == [] and out["initrd"] == [] and out["kubernetes-tests"] == []
            and not any(out[k] for k in ("repo", "scripts", "envtest", "builder", "firecracker", "cloud-hypervisor",
                                          "e2e", "kubernetes", "plugins")))


def without(*gone):
    return {1: jobs([n for n in EVERY if n not in gone])}


def check_job_list():
    """FULL_JOBS names what the workflows run."""
    root = os.path.dirname(os.path.dirname(HERE))
    with open(os.path.join(root, ".github/workflows/ci.yml")) as f:
        text = f.read()
    with open(SCRIPT) as f:
        space = {"__name__": "ci_passed", "__file__": SCRIPT}
        exec(compile(f.read(), SCRIPT, "exec"), space)

    def groups(variable, key):
        block = re.search(r"%s='\[\n(.*?)\n\s*\]'" % variable, text, re.S).group(1)
        return [json.loads(line.strip().rstrip(",").replace("\\n", " "))[key] for line in block.splitlines()]

    expected = {"go (%s)" % n for n in groups("go_groups", "name")}
    expected |= {"rust (%s)" % n for n in groups("rust_groups", "ws")}
    expected |= {"initrd (%s)" % name for name, initrd in zip(groups("rust_groups", "name"),
                                                               groups("rust_groups", "initrd")) if initrd}
    drivers = re.search(r"driver: \[(.*?)\]\n\s+shard: \[(.*?)\]", text)
    expected |= {"e2e (%s, shard %s)" % (d, s) for d in drivers.group(1).split(", ")
                 for s in drivers.group(2).split(", ")}
    tests = re.search(r"kubernetes_tests='(\[\"kubernetes\",.*?\])'", text).group(1)
    expected |= {"kubernetes / %s" % t for t in json.loads(tests)}
    block = text[text.index("\njobs:\n"):]
    plain = set(re.findall(r"^  ([a-z0-9-]+):\n", block, re.M))
    plain -= {"go", "rust", "initrd", "e2e", "kubernetes", "plugins", "gate"}
    expected |= plain | {"ci-ok", "plugins / plugins"}
    got = set(space["FULL_JOBS"])
    if got != expected:
        print("ci-passed-test: FULL_JOBS lacks %s and has %s beyond the workflows"
              % (sorted(expected - got), sorted(got - expected)), file=sys.stderr)
        return 1
    return 0


def main():
    old = (NOW - datetime.timedelta(hours=25)).strftime("%Y-%m-%dT%H:%M:%SZ")
    gone = a_run()
    gone["referenced_workflows"] = [dict(gone["referenced_workflows"][0], ref="refs/heads/dev")]
    cases = [
        ("the same tree", answers(), nothing_runs),
        ("another tree", answers(tree="t2"), everything_runs),
        ("a failed run", answers(runs=[a_run(conclusion="failure")]), everything_runs),
        ("a cancelled run", answers(runs=[a_run(conclusion="cancelled")]), everything_runs),
        ("a fork's run", answers(runs=[a_run(head_repository={"full_name": "other/repo"})]), everything_runs),
        ("a fork's pull request", answers(pull={"head": {"sha": HEAD, "repo": {"full_name": "other/repo"}}}),
         everything_runs),
        ("an open pull request", answers(pull={"merged_at": None}), everything_runs),
        ("another workflow", answers(runs=[a_run(path=".github/workflows/other.yml")]), everything_runs),
        ("a run older than a day", answers(runs=[a_run(created_at=old)]), everything_runs),
        ("no merge commit recorded", answers(runs=[gone]), everything_runs),
        ("an API that fails", answers(ran={}), lambda out: out == {}),
        ("a failed job", answers(ran={1: jobs(EVERY, conclusion="failure")}), everything_runs),
        ("one job that did not run", answers(ran=without("go (host)")),
         lambda out: names(out["go"]) == ["host"] and out["rust"] == [] and not out["e2e"]),
        ("the repo job without its shell tests", answers(ran={1: jobs(EVERY, steps=STEPS[:1])}),
         lambda out: out["repo"] and out["scripts"] and out["go"] == []),
        ("a base with another tree", answers(base_tree="t9"),
         lambda out: out["repo"] and out["scripts"] and out["go"] == []),
        ("no upgrade jobs", answers(ran=without("kubernetes / kubernetes-upgrade", "kubernetes / host-upgrade")),
         lambda out: out["kubernetes"] and out["kubernetes-tests"] == ["kubernetes-upgrade", "host-upgrade"]),
        ("one end-to-end shard missing", answers(ran=without(E2E[4])),
         lambda out: out["e2e"] and names(out["initrd"]) == ["guest-agent", "converter"]),
        ("two runs that passed the jobs between them",
         answers(runs=[a_run(), a_run(id=2, html_url="url-2")],
                 ran={1: jobs([n for n in EVERY if n != "plugins / plugins"]), 2: jobs(["plugins / plugins"])}),
         nothing_runs),
    ]
    bad = check_job_list()
    with tempfile.TemporaryDirectory() as tmp:
        stub = os.path.join(tmp, "gh")
        with open(stub, "w") as f:
            f.write(STUB)
        os.chmod(stub, 0o755)
        for label, given, wanted in cases:
            out = select(tmp, copy.deepcopy(given))
            try:
                right = wanted(out)
            except KeyError:
                right = False
            if not right:
                print("ci-passed-test: %s: wrote %s" % (label, out), file=sys.stderr)
                bad += 1
    print("ci-passed-test: %d case(s) and the job list, %d failed" % (len(cases), bad))
    sys.exit(1 if bad else 0)


if __name__ == "__main__":
    main()
