#!/usr/bin/env python3
"""Filters a diffharness report: drops the differences of token-API task revisions.

The token API (MCP, public API) shows a task's version as its revision, a hash of the version and updated_at
(pages::revision). updated_at differs between the two servers, so every revision differs; the steps that send a
revision back (expected_version) still prove that each side accepts its own. Usage: d8b-revision-filter.py REPORT
"""
import re
import sys

rev = re.compile(r'^\s+body \S*/version: A=(\d+) B=(\d+)$')
lines = open(sys.argv[1]).read().splitlines()
out, head, kept, steps = [], None, [], 0


def flush():
    global steps
    if head is not None and kept:
        out.append(head)
        out.extend(kept)
        steps += 1


for line in lines:
    if line.startswith("== step"):
        flush()
        head, kept = line, []
    elif line.startswith("== "):
        flush()
        head, kept = None, []
        out.append(line)
    elif head is not None:
        m = rev.match(line)
        if not (m and int(m.group(1)) > 10**12 and int(m.group(2)) > 10**12):
            kept.append(line)
    else:
        out.append(line)
flush()
print("\n".join(out))
print(f"== after the revision filter: {steps} steps differ")
