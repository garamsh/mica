#!/usr/bin/env python3
"""Median over the rounds of each case's p50, p99 and rate, with the lowest and highest p99. Usage: summary.py <log...>"""
import re, statistics as st, sys
for path in sys.argv[1:]:
    rows, ctx, sub, prev = {}, "", "", ""
    print("==", path.rsplit("/", 1)[-1])
    for l in open(path, errors="replace"):
        l = l.rstrip()
        if l.startswith("# "): ctx = re.sub(r" round.*", "", l[2:]); continue
        m = re.search(r"^(.*?) ?n=(\d+) p50=(\S+) p90=\S+ p99=(\S+)", l)
        if m:
            name = re.sub(r"syncerr=\S+|got=\S+|[\d.]+fps [\d.]+MB/s|[\d.]+fps|\b\d+MB/s", "", m[1]).rstrip()
            if m[1].startswith(" "): name = prev + " |" + name
            else: name = prev = (sub + ": " if name.startswith("view") else "") + name.strip()
            r = re.search(r"([\d.]+)fps(?: ([\d.]+)MB/s)?", m[1].split("got=")[-1])
            rows.setdefault((ctx, name), []).append((float(m[3]), float(m[4]), r and r[0] or "", int(m[2])))
        elif "vmm cpu" in l: rows.setdefault((ctx, prev + " | VMM cpu %"), []).append((float(l.split()[-1][:-1]), 0, "", 1))
        elif l and not l.startswith(("BAD", "guest")): sub = l
    for (c, n), v in rows.items():
        if n.endswith("cpu %"): print(f"{c:22} {n:75} {st.median(x[0] for x in v):.0f}"); continue
        p99 = [x[1] for x in v]
        print(f"{c:22} {n:75} rounds={len(v)} n={sum(x[3] for x in v)} p50={st.median(x[0] for x in v):.2f} p99={st.median(p99):.2f} [{min(p99):.2f}-{max(p99):.2f}] {v[-1][2]}")
