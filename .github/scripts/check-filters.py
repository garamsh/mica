#!/usr/bin/env python3
"""Checks .github/workflows/ci.yml against the repository: that its jobs run what make ci runs, and
its path filters against the files the Go tests read.

The first: go_groups holds each module of go.work once, rust_groups each workspace of
RUST_WORKSPACES once and each target of build-initrd once, each CI_ list of the Makefile is run as
make ci-<name> (CI_INITRD is the initrd matrix), and the rules ci, lint, format, test and build name
no check beside those lists.

A pull request runs the go job of a group only when a path its filter lists changes. A test that
reads a file outside its own module (os.ReadFile("../../docs/..."), exec.Command with Dir set to
another unit, a template under packaging/) is skipped when only that file changes, and the miss
shows on the daily run on dev. This script finds those reads and fails when the filter of the group
that runs the test does not list the file.

How it reads: every *_test.go is scanned for string literals that start with ../ and for
filepath.Join calls whose arguments are all string literals and start with "..". Each is resolved
against the directory of the test file; a result that exists and lies outside the file's module is
a dependency. The group of the module is read from go_groups in the select step of ci.yml, its
filter from the filters of the paths step. The scan sees literals only: a path built from a variable
or found through runtime.Caller is invisible to it, and a filter it passes can still be incomplete. A read of the checkout's root, as a test that builds
a unit from it makes, names no path and is skipped.

Usage: check-filters.py [repository root]   (default: the current directory)
"""
import json
import os
import re
import subprocess
import sys


def fail(msg):
    print("check-filters: " + msg, file=sys.stderr)
    sys.exit(1)


def read_filters(text):
    """The filters block of the paths step, as {name: [pattern, ...]} with aliases expanded.

    The block is the restricted YAML the workflow uses: `name:` or `name: &anchor`, then
    `- pattern` or `- *anchor` lines. Anything else is an error, so a change of form is not
    silently misread.
    """
    m = re.search(r"- uses: dorny/paths-filter@\S+.*?\n\s+id: paths\n.*?filters: \|\n(.*?)\n      # ", text, re.S)
    if not m:
        fail("cannot find the filters of the paths step in ci.yml")
    filters, anchors, current = {}, {}, None
    for raw in m.group(1).splitlines():
        line = raw.strip()
        if not line or line.startswith("#"):
            continue
        head = re.fullmatch(r"([A-Za-z0-9_-]+):(?: &([A-Za-z0-9_-]+))?", line)
        if head:
            current = head.group(1)
            filters[current] = []
            if head.group(2):
                anchors[head.group(2)] = current
            continue
        item = re.fullmatch(r"- (.+)", line)
        if not item or current is None:
            fail("cannot read the filter line " + repr(raw))
        value = item.group(1)
        if value.startswith("*"):
            ref = anchors.get(value[1:])
            if ref is None:
                fail("alias " + value + " is used before its anchor")
            filters[current].extend(filters[ref])
        else:
            filters[current].append(value.strip("'\""))
    return filters


def read_groups(text):
    m = re.search(r"go_groups='(\[.*?\])'", text, re.S)
    if not m:
        fail("cannot find go_groups in ci.yml")
    return json.loads(m.group(1))


# The names an aggregate rule may spell out; every check reaches it through the CI_ lists.
NAMED = {"ci": {"lint", "format", "test", "build"}, "lint": set(), "format": set(),
         "test": {"erofs-utils", "channel-binaries"}, "build": set()}


def same(what, listed, wanted):
    if sorted(listed) != sorted(wanted):
        fail("%s: ci.yml has [%s], the repository has [%s]" % (what, " ".join(sorted(listed)), " ".join(sorted(wanted))))


def check_jobs(root, text):
    with open(os.path.join(root, "Makefile")) as f:
        makefile = f.read()

    def words(pattern, what):
        m = re.search(pattern, makefile, re.M)
        if not m:
            fail("cannot find " + what + " in the Makefile")
        return m.group(1).split()

    work = json.loads(subprocess.run(["go", "work", "edit", "-json"], cwd=root, check=True, capture_output=True, text=True).stdout)
    modules = [os.path.normpath(u["DiskPath"]) for u in work["Use"]]
    same("modules of go_groups and go.work",
         [os.path.normpath(m) for g in read_groups(text) for m in g["modules"].split()], modules)

    m = re.search(r"rust_groups='(\[.*?\])'", text, re.S)
    if not m:
        fail("cannot find rust_groups in ci.yml")
    rust = json.loads(m.group(1))
    same("workspaces of rust_groups and RUST_WORKSPACES", [w for g in rust for w in g["ws"].split()],
         words(r"^RUST_WORKSPACES := (.+)$", "RUST_WORKSPACES"))
    same("initrd targets of rust_groups and build-initrd", [t for g in rust for t in g["initrd"].split()],
         words(r"^build-initrd: (.+)$", "the rule build-initrd"))

    commands = "\n".join(line for line in text.splitlines() if not line.lstrip().startswith("#"))
    lists = re.findall(r"^CI_([A-Z]+) :=", makefile, re.M)
    lists = [n.lower() for n in lists if n not in ("TARGETS", "INITRD")]
    if not lists:
        fail("the Makefile has no CI_ list")
    for name in lists:
        if not re.search(r"\bmake\b[^\n]*\bci-%s\b" % name, commands):
            fail("no step of ci.yml runs make ci-" + name)

    for rule, allowed in NAMED.items():
        prerequisites = words(r"^%s: (.+)$" % rule, "the rule " + rule)
        rest, n = " ".join(prerequisites), 1
        while n:  # innermost first: $(filter lint-%,$(CI_TARGETS))
            rest, n = re.subn(r"\$\([^()]*\)", " ", rest)
        literal = set(rest.split())
        if literal - allowed:
            fail("the rule %s names %s: add a check to a CI_ list, which ci.yml runs" % (rule, " ".join(sorted(literal - allowed))))
    print("check-filters: ci.yml runs make ci: %d module(s), %d Rust workspace(s), the initrds and %d CI_ list(s)"
          % (len(modules), sum(len(g["ws"].split()) for g in rust), len(lists)))


def glob_regex(pattern):
    out, i = "", 0
    while i < len(pattern):
        if pattern.startswith("**/", i):
            out += "(?:.*/)?"
            i += 3
        elif pattern.startswith("**", i):
            out += ".*"
            i += 2
        elif pattern[i] == "*":
            out += "[^/]*"
            i += 1
        else:
            out += re.escape(pattern[i])
            i += 1
    return re.compile(out + r"\Z")


def selected(patterns, path):
    """some-with-excludes: a path counts when a positive pattern matches it and no negative one does."""
    pos = [p for p in patterns if not p.startswith("!")]
    neg = [p[1:] for p in patterns if p.startswith("!")]
    return any(glob_regex(p).match(path) for p in pos) and not any(glob_regex(p).match(path) for p in neg)


def covers(patterns, dep, is_dir):
    if selected(patterns, dep):
        return True
    if is_dir:
        if selected(patterns, dep + "/x"):
            return True
        # a pattern narrower than the directory, such as image/pkgs/*/initramfs.list
        return any(p.startswith(dep + "/") for p in patterns if not p.startswith("!"))
    return False


JOIN = re.compile(r"filepath\.Join\(((?:\s*\"[^\"\n]*\"\s*,?)+)\s*\)")
LITERAL = re.compile(r"\"((?:\.\./)+[^\"\n]*)\"")


def reads(source):
    """The relative paths a test file names: ../ literals and all-literal filepath.Join calls."""
    found = set()
    for m in JOIN.finditer(source):
        parts = re.findall(r"\"([^\"\n]*)\"", m.group(1))
        if parts and parts[0] == "..":
            found.add("/".join(parts))
    for m in LITERAL.finditer(source):
        found.add(m.group(1))
    return found


def main():
    root = os.path.abspath(sys.argv[1] if len(sys.argv) > 1 else ".")
    with open(os.path.join(root, ".github/workflows/ci.yml")) as f:
        text = f.read()
    check_jobs(root, text)
    filters = read_filters(text)
    module_group = {}
    for g in read_groups(text):
        if "go-" + g["name"] not in filters:
            fail("group " + g["name"] + " has no filter go-" + g["name"])
        for mod in g["modules"].split():
            module_group[mod.removeprefix("./")] = g["name"]

    files = subprocess.run(["git", "-C", root, "ls-files", "*_test.go"], check=True, capture_output=True, text=True).stdout.split()
    checked, missing = 0, {}
    for rel in files:
        mod = next((m for m in module_group if rel.startswith(m + "/")), None)
        if mod is None:
            fail(rel + " is in no module of go_groups")
        with open(os.path.join(root, rel), encoding="utf-8") as f:
            source = f.read()
        for ref in reads(source):
            target = os.path.normpath(os.path.join(os.path.dirname(rel), ref))
            if target.startswith("..") or target == mod or target.startswith(mod + "/"):
                continue
            # a prefix such as ../../image/pkgs/ + name names the directory
            if target == ".":  # the checkout itself: what the test builds from it is not a path
                continue
            while target and not os.path.exists(os.path.join(root, target)):
                target = os.path.dirname(target)
            if not target or target == mod or target.startswith(mod + "/"):
                continue
            checked += 1
            group = module_group[mod]
            is_dir = os.path.isdir(os.path.join(root, target))
            if not covers(filters["go-" + group], target, is_dir):
                missing.setdefault((group, target), set()).add(rel)

    for (group, target), tests in sorted(missing.items()):
        print("go (%s) runs a test that reads %s, which filter go-%s does not list:" % (group, target, group), file=sys.stderr)
        for t in sorted(tests):
            print("    " + t, file=sys.stderr)
    if missing:
        fail("%d dependency(ies) of %d read(s) are not in their group's filter" % (len(missing), checked))
    print("check-filters: %d read(s) of a file outside its module in %d test file(s), each in its group's filter" % (checked, len(files)))


main()
