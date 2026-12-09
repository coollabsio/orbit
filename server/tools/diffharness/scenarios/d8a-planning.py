#!/usr/bin/env python3
"""Writes the D8a-B scenarios (public API, task planning) into the folder of this script:

- d8a-planning-setup.json: project rename, statuses, labels, milestones, cycles, status and milestone reorders
- d8a-planning-projects.json: bulk updates, task reorders, GitHub links, project members, project trash
- d8a-planning-fields-views.json: the task field gallery, project fields, field values, saved views, favorites
- d8a-planning-social.json: relations, time entries, notifications

Base: d8a-planning-prep.sh (sqlite or pg); it prints the --var flags. Tokens: tok_w (tasks:write, project pa only),
tok_r (tasks:read, pa only), tok_all (owner, tasks:write, all projects), tok_sa (service account, all projects),
tok_m (member, tasks:write, all projects), tok_docs (docs:read only), tok_rd (owner, tasks:read docs:read chat:read,
all projects). Project pb is in no limited token's grant. Each scenario makes its own tasks and projects, so they
run on the same base in any order.

    python3 d8a-planning.py
"""
import json
import os
import re

P = "/api/public/v1/workspaces/${ws}"
MISSING = "01a23dc1-0000-7000-8000-0000000000ff"  # a v7 id that names nothing


def bearer(name):
    return {"authorization": "Bearer ${%s}" % name}


W, R, ALL, SA, M, DOCS, RD = (bearer(n) for n in ("tok_w", "tok_r", "tok_all", "tok_sa", "tok_m", "tok_docs",
                                                    "tok_rd"))
NONE = {}
steps = []


def http(method, path, header=W, body=None, capture=None, raw=None):
    step = {"kind": "http", "method": method, "path": path if path.startswith("/api/") else P + path}
    step["header"] = dict(header)
    if body is not None:
        text = json.dumps(body, ensure_ascii=False)
        # A captured version is a number: send it unquoted.
        numeric = re.sub(r'"(\$\{[a-z0-9_]+_v\d*\})"', r"\1", text)
        if numeric == text:
            step["json"] = body
        else:
            raw = numeric
    if raw is not None:
        step["text"] = raw
        step["header"]["content-type"] = "application/json"
    if capture:
        step["capture"] = capture
    steps.append(step)


def each(method, path, headers, body=None):
    for header in headers:
        http(method, path, header=header, body=body)


def write(name):
    global steps
    here = os.path.dirname(os.path.abspath(__file__))
    with open(os.path.join(here, name + ".json"), "w") as out:
        json.dump({"version": 1, "name": name, "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
                  out, indent=1, ensure_ascii=False)
        out.write("\n")
    steps = []


def statuses(prefix, project="${pa}"):
    """Captures the first two statuses of a project (Backlog/Todo order of the seed)."""
    http("GET", "/projects/%s/statuses" % project, header=ALL,
         capture={prefix + "s0": "/items/0/id", prefix + "s1": "/items/1/id"})


def task(var, title, project="${pa}", status="${st_s0}", header=ALL, extra=None):
    body = {"project_id": project, "status_id": status, "title": title}
    body.update(extra or {})
    http("POST", "/tasks", header=header, body=body,
         capture={var: "/id", var + "_v": "/version", var + "_ident": "/identifier"})


# ---- setup and plans ----

statuses("st_")
http("GET", "/projects", header=W, capture={"pa_v": "/items/0/version"})
# Project rename: scope, grant, body, color, name, version.
each("PATCH", "/projects/${pa}", [R, DOCS, NONE], {"expected_version": 0})
http("PATCH", "/projects/${pb}", body={"expected_version": 0, "name": "X"})
http("PATCH", "/projects/nope", body={"expected_version": 0})
http("PATCH", "/projects/${pa}", body={"expected_version": 0, "bogus": 1})
http("PATCH", "/projects/${pa}", raw="{")
http("PATCH", "/projects/${pa}", body={"name": "No version"})
http("PATCH", "/projects/${pa}", body={"expected_version": "${pa_v}", "color": "red"})
http("PATCH", "/projects/${pa}", body={"expected_version": "${pa_v}", "name": "   "})
http("PATCH", "/projects/${pa}", body={"expected_version": 999, "name": "Stale"})
http("PATCH", "/projects/${pa}", body={"expected_version": "${pa_v}", "name": " Foundation 2 ", "color": "#ABCDEF"},
     capture={"pa_v2": "/version"})
http("PATCH", "/projects/${pa}", header=ALL, body={"expected_version": "${pa_v2}"})
http("PATCH", "/projects/${pb}", header=ALL, body={"expected_version": 0, "color": "#00ff00"})

# Statuses.
each("POST", "/projects/${pa}/statuses", [R, NONE], {"name": "Review", "category": "started"})
http("POST", "/projects/${pb}/statuses", body={"name": "Review", "category": "started"})
http("POST", "/projects/${pa}/statuses", body={"name": "Review"})
http("POST", "/projects/${pa}/statuses", body={"name": "Review", "category": "duplicate"})
http("POST", "/projects/${pa}/statuses", body={"name": "", "category": "started"})
http("POST", "/projects/${pa}/statuses", body={"name": "Review", "category": "started", "color": "#12345"})
http("POST", "/projects/${pa}/statuses", body={"name": "Review", "category": "started", "description": "x" * 20001})
http("POST", "/projects/${pa}/statuses", body={"name": "Review", "category": "started"},
     capture={"review": "/id", "review_v": "/version"})
http("POST", "/projects/${pa}/statuses",
     body={"name": "Shipped", "category": "completed", "color": "#AABBCC", "description": "Out", "position": 0},
     capture={"shipped": "/id", "shipped_v": "/version"})
http("POST", "/projects/${pa}/statuses", body={"name": "Gone", "category": "cancelled"},
     capture={"gone": "/id", "gone_v": "/version"})
http("PATCH", "/projects/${pa}/statuses/${review}", body={"expected_version": 99, "name": "Stale"})
http("PATCH", "/projects/${pa}/statuses/${review}", body={"expected_version": "${review_v}", "category": "nope"})
http("PATCH", "/projects/${pa}/statuses/" + MISSING, body={"expected_version": 0})
http("PATCH", "/projects/${pa}/statuses/${review}",
     body={"expected_version": "${review_v}", "name": "In review", "description": "", "color": "#000000",
           "position": 7}, capture={"review_v2": "/version"})
http("PATCH", "/projects/${pa}/statuses/${review}", body={"expected_version": "${review_v2}", "category": "started"})
http("PATCH", "/projects/${pa}/statuses/nope", body={"expected_version": 0})
# Status reorder.
http("POST", "/projects/${pa}/statuses/reorder", body={"items": []})
http("POST", "/projects/${pa}/statuses/reorder", body={"items": [{"id": "x", "expected_version": 0, "position": 1}]})
http("POST", "/projects/${pa}/statuses/reorder",
     body={"items": [{"id": "${shipped}", "expected_version": 0, "position": 1},
                     {"id": "${shipped}", "expected_version": 0, "position": 2}]})
http("POST", "/projects/${pa}/statuses/reorder", body={"items": [{"id": "${shipped}", "expected_version": 5,
                                                                  "position": 1}]})
http("POST", "/projects/${pa}/statuses/reorder", body={"items": [{"id": "${shipped}", "position": 1}]})
http("POST", "/projects/${pb}/statuses/reorder", body={"items": [{"id": "${shipped}", "expected_version": 0,
                                                                  "position": 1}]})
http("POST", "/projects/${pa}/statuses/reorder", header=R, body={"items": []})
http("POST", "/projects/${pa}/statuses/reorder",
     body={"items": [{"id": "${shipped}", "expected_version": "${shipped_v}", "position": 50},
                     {"id": "${gone}", "expected_version": "${gone_v}", "position": 40}]},
     capture={"shipped_v2": "/items/0/version", "gone_v2": "/items/1/version"})
http("POST", "/projects/${pa}/statuses/reorder", header=M,
     body={"items": [{"id": "${gone}", "expected_version": "${gone_v2}", "position": 41}]})
# Status deletes.
http("DELETE", "/projects/${pa}/statuses/${gone}")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=abc")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=1&x=2")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=99")
http("DELETE", "/projects/${pb}/statuses/${gone}?expected_version=0")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=${gone_v2}", header=R)
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=${gone_v2}", header=M)
task("used", "Uses review", status="${review}")
http("DELETE", "/projects/${pa}/statuses/${review}?expected_version=${review_v2}")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=${gone_v2}")
http("DELETE", "/projects/${pa}/statuses/${gone}?expected_version=${gone_v2}")

# Labels.
each("POST", "/projects/${pa}/labels", [R, NONE], {"name": "Bug"})
http("POST", "/projects/${pb}/labels", body={"name": "Bug"})
http("POST", "/projects/${pa}/labels", body={"name": "x" * 101})
http("POST", "/projects/${pa}/labels", body={"name": "Bug", "color": "blue"})
http("POST", "/projects/${pa}/labels", body={"color": "#ffffff"})
http("POST", "/projects/${pa}/labels", body={"name": " Bug "}, capture={"bug": "/id", "bug_v": "/version"})
http("POST", "/projects/${pa}/labels", body={"name": "Bug"})
http("POST", "/projects/${pa}/labels", body={"name": "Feature", "color": "#00FF00"},
     capture={"feat": "/id", "feat_v": "/version"})
http("PATCH", "/projects/${pa}/labels/${feat}", body={"expected_version": "${feat_v}", "name": "Bug"})
http("PATCH", "/projects/${pa}/labels/${feat}", body={"expected_version": 9, "name": "Feat"})
http("PATCH", "/projects/${pa}/labels/" + MISSING, body={"expected_version": 0})
http("PATCH", "/projects/${pa}/labels/${feat}", body={"expected_version": "${feat_v}", "name": "Feat",
                                                       "color": "#0000ff"}, capture={"feat_v2": "/version"})
http("PATCH", "/projects/${pa}/labels/${feat}", body={"expected_version": "${feat_v2}", "color": "#zzzzzz"})
http("DELETE", "/projects/${pa}/labels/${bug}")
http("DELETE", "/projects/${pa}/labels/${bug}?expected_version=7")
http("DELETE", "/projects/${pa}/labels/${bug}?expected_version=${bug_v}", header=M)
http("DELETE", "/projects/${pa}/labels/${bug}?expected_version=${bug_v}")
http("DELETE", "/projects/${pa}/labels/${bug}?expected_version=${bug_v}")

# Milestones.
each("POST", "/projects/${pa}/milestones", [R, DOCS, NONE], {"name": "Beta"})
http("POST", "/projects/${pb}/milestones", body={"name": "Beta"})
http("POST", "/projects/${pa}/milestones", body={"name": "Beta", "target_at": "next week"})
http("POST", "/projects/${pa}/milestones", body={"name": "Beta", "target_at": "2026-02-30"})
http("POST", "/projects/${pa}/milestones", body={"name": ""})
http("POST", "/projects/${pa}/milestones", body={"name": "Beta", "description": "y" * 20001})
http("POST", "/projects/${pa}/milestones", body={"name": "Beta", "target_at": "2026-12-01", "description": "  "},
     capture={"beta": "/id", "beta_v": "/version"})
http("POST", "/projects/${pa}/milestones", body={"name": "Beta"})
http("POST", "/projects/${pa}/milestones", body={"name": "GA", "target_at": "2026-12-24T08:30:00+02:00",
                                                  "description": "General"}, capture={"ga": "/id", "ga_v": "/version"})
http("POST", "/projects/${pa}/milestones", body={"name": "Day", "target_at": "2027-1-5"},
     capture={"day": "/id", "day_v": "/version"})
http("PATCH", "/projects/${pa}/milestones/${beta}", body={"expected_version": "${beta_v}", "target_at": "soon"})
http("PATCH", "/projects/${pa}/milestones/${beta}", body={"expected_version": 77, "name": "Late"})
http("PATCH", "/projects/${pa}/milestones/${beta}", body={"expected_version": "${beta_v}", "name": "GA"})
http("PATCH", "/projects/${pa}/milestones/${beta}",
     body={"expected_version": "${beta_v}", "name": " Beta 2 ", "target_at": None, "description": "Notes",
           "position": 3}, capture={"beta_v2": "/version"})
http("PATCH", "/projects/${pa}/milestones/${beta}",
     body={"expected_version": "${beta_v2}", "description": None, "target_at": "2026-12-02"},
     capture={"beta_v3": "/version"})
http("PATCH", "/projects/${pa}/milestones/nope", body={"expected_version": 0})
http("PATCH", "/projects/${pa}/milestones/" + MISSING, body={"expected_version": 0})
http("POST", "/projects/${pa}/milestones/reorder", body={"items": [{"id": "${ga}", "expected_version": "${ga_v}",
                                                                     "position": 0}, {"id": "${beta}",
                                                                     "expected_version": "${beta_v3}",
                                                                     "position": 1}]},
     capture={"ms_v": "/items/0/version"})
http("POST", "/projects/${pa}/milestones/reorder", body={"items": [{"id": "${ga}", "expected_version": 99,
                                                                     "position": 0}]})
http("POST", "/projects/${pa}/milestones/reorder", body={"items": [{"id": MISSING, "expected_version": 0,
                                                                     "position": 0}]})
http("GET", "/projects/${pa}/milestones", header=R, capture={"day_v2": "/items/2/version"})
http("DELETE", "/projects/${pa}/milestones/${day}?expected_version=99")
http("DELETE", "/projects/${pa}/milestones/${day}?expected_version=${day_v}", header=R)
http("DELETE", "/projects/${pa}/milestones/${day}?expected_version=${day_v}")
http("DELETE", "/projects/${pa}/milestones/${day}?expected_version=${day_v}")

# Cycles.
each("POST", "/projects/${pa}/cycles", [R, NONE], {})
http("POST", "/projects/${pb}/cycles", body={})
http("POST", "/projects/${pa}/cycles", body={"starts_at": "someday"})
http("POST", "/projects/${pa}/cycles", body={"ends_at": "later"})
http("POST", "/projects/${pa}/cycles", body={"starts_at": "2026-11-23", "ends_at": "2026-11-20"})
http("POST", "/projects/${pa}/cycles", body={"name": "x" * 201})
http("POST", "/projects/${pa}/cycles", body={"starts_at": "2026-11-23", "ends_at": "2026-12-07"},
     capture={"c1": "/id", "c1_v": "/version"})
http("POST", "/projects/${pa}/cycles", body={"starts_at": "2026-11-30", "ends_at": "2026-12-10"})
http("POST", "/projects/${pa}/cycles", body={"name": "  "}, capture={"c2": "/id", "c2_v": "/version"})
http("POST", "/projects/${pa}/cycles", body={"name": "Third", "starts_at": "2027-03-01"},
     capture={"c3": "/id"})
http("POST", "/projects/${pa}/cycles", body={"name": "Fourth", "ends_at": "2027-06-01T00:00:00Z"})
http("GET", "/projects/${pa}/cycles", header=R)
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v}", "name": "Sprint 1"},
     capture={"c1_v2": "/version"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v2}", "name": None},
     capture={"c1_v3": "/version"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v3}", "name": " "},
     capture={"c1_v4": "/version"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": 50, "name": "Stale"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v4}", "ends_at": "2026-12-20"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v4}", "ends_at": "2026-11-01"})
http("PATCH", "/projects/${pa}/cycles/${c1}", body={"expected_version": "${c1_v4}", "starts_at": "bad"})
http("PATCH", "/projects/${pa}/cycles/" + MISSING, body={"expected_version": 0})
task("cyc", "In a cycle", extra={"cycle_id": "${c1}"})
http("POST", "/projects/${pa}/cycles/${c1}/move-unfinished", header=R)
http("POST", "/projects/${pb}/cycles/${c1}/move-unfinished")
http("POST", "/projects/${pa}/cycles/nope/move-unfinished")
http("POST", "/projects/${pa}/cycles/" + MISSING + "/move-unfinished")
http("POST", "/projects/${pa}/cycles/${c1}/move-unfinished")
http("POST", "/projects/${pa}/cycles/${c1}/move-unfinished")
http("POST", "/projects/${pa}/cycles/${c3}/move-unfinished")
http("DELETE", "/projects/${pa}/cycles/${c2}?expected_version=88")
http("DELETE", "/projects/${pa}/cycles/${c2}")
http("DELETE", "/projects/${pa}/cycles/${c2}?expected_version=${c2_v}")
http("DELETE", "/projects/${pa}/cycles/${c2}?expected_version=${c2_v}")
write("d8a-planning-setup")

# ---- bulk, reorder, members, project trash ----

statuses("st_")
task("t1", "Bulk one")
task("t2", "Bulk two")
http("GET", "/projects/${pb}/statuses", header=ALL, capture={"pb_s0": "/items/0/id"})
task("tb", "In other project", project="${pb}", status="${pb_s0}")
http("GET", "/projects/${pa}/labels", header=ALL)
each("POST", "/tasks/bulk", [R, DOCS, NONE], {"updates": []})
http("POST", "/tasks/bulk", body={"updates": []})
http("POST", "/tasks/bulk", body={})
http("POST", "/tasks/bulk", body={"updates": [{"expected_version": 0}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": 0, "nope": 1}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}", "title": " "}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}", "priority": "max"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}"},
                                              {"task": "${t1_ident}", "expected_version": "${t1_v}"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${tb}", "expected_version": "${tb_v}", "title": "X"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}",
                                               "project_id": "${pb}"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}",
                                               "parent_task_id": "${tb}"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}",
                                               "duplicate_of_id": "${tb}"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}",
                                               "duplicate_of_id": "NOPE-1"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": 999, "title": "Stale"}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "MISSING-1", "expected_version": 0}]})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t1}", "expected_version": "${t1_v}",
                                               "recurrence": {"bogus": 1}}]})
http("POST", "/tasks/bulk", body={"updates": [
    {"task": "${t1}", "expected_version": "${t1_v}", "title": "Bulk one!", "priority": "high",
     "due_at": "2026-12-20T00:00:00Z", "estimate": 3, "status_id": "${st_s1}"},
    {"task": "${t2_ident}", "expected_version": "${t2_v}", "parent_task_id": "${t1_ident}", "due_at": None,
     "estimate": None}]}, capture={"t1_v2": "/items/0/version", "t2_v2": "/items/1/version"})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t2}", "expected_version": "${t2_v2}",
                                               "parent_task_id": None, "duplicate_of_id": "${t1}"}]},
     capture={"t2_v3": "/items/0/version"})
http("POST", "/tasks/bulk", body={"updates": [{"task": "${t2}", "expected_version": "${t2_v3}",
                                               "duplicate_of_id": None}]}, capture={"t2_v4": "/items/0/version"})
# A move needs both projects approved; the token for all projects moves the task and back.
http("POST", "/tasks/bulk", header=ALL, body={"updates": [{"task": "${t2}", "expected_version": "${t2_v4}",
                                                           "project_id": "${pb}"}]},
     capture={"t2_v5": "/items/0/version"})
http("POST", "/tasks/bulk", header=ALL, body={"updates": [{"task": "${t2}", "expected_version": "${t2_v5}",
                                                           "project_id": "${pa}"}]},
     capture={"t2_v6": "/items/0/version"})
# Reorder tasks.
each("POST", "/tasks/reorder", [R, NONE], {"items": []})
http("POST", "/tasks/reorder", body={"items": []})
http("POST", "/tasks/reorder", body={"items": [{"id": "${t1}", "expected_version": "${t1_v2}"}]})
http("POST", "/tasks/reorder", body={"items": [{"id": "${t1}", "expected_version": "${t1_v2}", "position": 1},
                                               {"id": "${t1_ident}", "expected_version": "${t1_v2}",
                                                "position": 2}]})
http("POST", "/tasks/reorder", body={"items": [{"id": "${tb}", "expected_version": "${tb_v}", "position": 1}]})
http("POST", "/tasks/reorder", body={"items": [{"id": "nope", "expected_version": 0, "position": 1}]})
http("POST", "/tasks/reorder", body={"items": [{"id": "${t1}", "expected_version": 999, "position": 1}]})
http("POST", "/tasks/reorder", body={"items": [{"id": "${t1}", "expected_version": "${t1_v2}", "position": -5},
                                               {"id": "${t2_ident}", "expected_version": "${t2_v6}",
                                                "position": 9000}]})
# GitHub links.
http("GET", "/tasks/${t1}/github-links", header=R)
http("GET", "/tasks/${t1_ident}/github-links", header=DOCS)
http("GET", "/tasks/${tb}/github-links", header=R)
http("GET", "/tasks/MISSING-9/github-links", header=R)
http("GET", "/tasks/${t1}/github-links", header=NONE)
# Project members.
http("GET", "/projects/${pa}/members", header=R)
http("GET", "/projects/${pb}/members", header=R)
http("GET", "/projects/nope/members", header=R)
http("GET", "/projects/${pa}/members", header=DOCS)
http("POST", "/projects/${pa}/members", header=R, body={"user_id": "${member}"})
http("POST", "/projects/${pa}/members", body={"user_id": "nope"})
http("POST", "/projects/${pa}/members", body={})
http("POST", "/projects/${pa}/members", body={"user_id": MISSING})
http("POST", "/projects/${pb}/members", body={"user_id": "${member}"})
http("POST", "/projects/${pa}/members", body={"user_id": "${member}"})
http("POST", "/projects/${pa}/members", body={"user_id": "${member}"})
http("POST", "/projects/${pa}/members", header=SA, body={"user_id": "${member}"})
http("GET", "/projects/${pa}/members", header=R)
http("DELETE", "/projects/${pa}/members/${member}", header=M)
http("DELETE", "/projects/${pa}/members/nope")
http("DELETE", "/projects/${pb}/members/${member}")
http("DELETE", "/projects/${pa}/members/" + MISSING)
http("DELETE", "/projects/${pa}/members/${member}", header=R)
http("DELETE", "/projects/${pa}/members/${member}")
http("DELETE", "/projects/${pa}/members/${member}")
# Project trash: a new project, deleted, listed, restored, deleted again and purged.
http("POST", "/projects", header=ALL, body={"name": "Doomed", "key": "DMD"}, capture={"pd": "/id", "pd_v": "/version"})
http("POST", "/projects", header=ALL, body={"name": "Doomed 2", "key": "DM2"},
     capture={"pd2": "/id", "pd2_v": "/version"})
http("DELETE", "/projects/${pd}?expected_version=${pd_v}")
http("DELETE", "/projects/${pd}?expected_version=${pd_v}", header=R)
http("DELETE", "/projects/${pd}", header=ALL)
http("DELETE", "/projects/${pd}?expected_version=42", header=ALL)
http("DELETE", "/projects/${pd}?expected_version=${pd_v}", header=M)
http("DELETE", "/projects/${pd}?expected_version=${pd_v}", header=ALL)
http("DELETE", "/projects/${pd2}?expected_version=${pd2_v}", header=SA)
http("GET", "/projects/trash", header=W)
http("GET", "/projects/trash", header=RD)
http("GET", "/projects/trash?limit=0", header=ALL)
http("GET", "/projects/trash?limit=101", header=ALL)
http("GET", "/projects/trash?limit=x", header=ALL)
http("GET", "/projects/trash?cursor=garbage", header=ALL)
http("GET", "/projects/trash?cursor=" + "c" * 4097, header=ALL)
http("GET", "/projects/trash?limit=1", header=ALL, capture={"cur": "/next_cursor"})
http("GET", "/projects/trash?limit=1&cursor=${cur}", header=ALL)
http("GET", "/projects/trash", header=M)
http("GET", "/projects/trash/${pd}", header=ALL, capture={"pd_v2": "/version"})
http("GET", "/projects/trash/${pd}", header=W)
http("GET", "/projects/trash/${pa}", header=ALL)
http("GET", "/projects/trash/nope", header=ALL)
http("GET", "/projects/trash/" + MISSING, header=DOCS)
http("POST", "/projects/${pd}/restore", header=W, body={"expected_version": "${pd_v2}"})
http("POST", "/projects/${pd}/restore", header=ALL, body={})
http("POST", "/projects/${pd}/restore", header=ALL, body={"expected_version": 1234})
http("POST", "/projects/${pa}/restore", header=ALL, body={"expected_version": 0})
http("POST", "/projects/${pd}/restore", header=M, body={"expected_version": "${pd_v2}"})
http("POST", "/projects/${pd}/restore", header=ALL, body={"expected_version": "${pd_v2}"}, capture={"pd_v3": "/version"})
http("POST", "/projects", header=ALL, body={"name": "Taker", "key": "DM2"})
http("GET", "/projects/trash/${pd2}", header=ALL, capture={"pd2_v2": "/version"})
http("DELETE", "/projects/${pd}/permanent", header=ALL)
http("DELETE", "/projects/${pd}/permanent", header=W)
http("DELETE", "/projects/${pd}?expected_version=${pd_v3}", header=ALL)
http("DELETE", "/projects/${pd}/permanent", header=M)
http("DELETE", "/projects/${pd}/permanent", header=R)
http("DELETE", "/projects/${pd}/permanent", header=SA)
http("DELETE", "/projects/nope/permanent", header=ALL)
http("DELETE", "/projects/" + MISSING + "/permanent", header=ALL)
# Empty trash.
http("DELETE", "/tasks/${t1}?expected_version=${t1_v2}", header=ALL)
http("POST", "/tasks/trash/empty", header=W)
http("POST", "/tasks/trash/empty", header=RD)
http("POST", "/tasks/trash/empty", header=M)
http("POST", "/tasks/trash/empty", header=ALL)
http("POST", "/tasks/trash/empty", header=SA)
write("d8a-planning-projects")

# ---- task fields and saved views ----

http("GET", "/projects/${pa}/statuses", header=ALL, capture={"st_s0": "/items/0/id"})
task("f1", "Has fields")
http("GET", "/projects/${pb}/statuses", header=ALL, capture={"pb_s0": "/items/0/id"})
task("fb", "Other fields", project="${pb}", status="${pb_s0}")
each("GET", "/task-fields", [W, R, DOCS, NONE, SA])
each("POST", "/task-fields", [R, DOCS], {"name": "Size", "kind": "number"})
http("POST", "/task-fields", body={"name": "Size", "kind": "weight"})
http("POST", "/task-fields", body={"name": "Size"})
http("POST", "/task-fields", body={"name": "", "kind": "number"})
http("POST", "/task-fields", body={"name": "Tier", "kind": "select", "options": [{"name": "Gold"}]})
http("POST", "/task-fields", body={"name": "Tier", "kind": "select", "options": [{"name": "Gold", "color": "#ffd700",
                                                                                   "extra": 1}]})
http("POST", "/task-fields", body={"name": "Tier", "kind": "text", "options": [{"name": "Gold", "color": "#ffd700"}]})
http("POST", "/task-fields", body={"name": "Size", "kind": "number"}, capture={"size": "/id", "size_v": "/version"})
http("POST", "/task-fields", body={"name": "size", "kind": "text"})
http("POST", "/task-fields", header=ALL,
     body={"name": "Tier", "kind": "select", "options": [{"name": "Gold", "color": "#FFD700"},
                                                        {"name": "Silver", "color": "#c0c0c0"}]},
     capture={"tier": "/id", "tier_v": "/version", "gold": "/options/0/id"})
http("POST", "/task-fields", header=SA, body={"name": "Link", "kind": "url"}, capture={"link": "/id"})
http("POST", "/task-fields", header=M, body={"name": "Done", "kind": "checkbox"},
     capture={"done": "/id", "done_v": "/version"})
http("PATCH", "/task-fields/${size}", body={"expected_version": "${size_v}", "name": "Points"})
http("PATCH", "/task-fields/${size}", header=ALL, body={"expected_version": 9, "name": "Points"})
http("PATCH", "/task-fields/${size}", header=ALL, body={"expected_version": "${size_v}", "name": "Tier"})
http("PATCH", "/task-fields/${size}", header=ALL, body={"expected_version": "${size_v}",
                                                         "options": [{"name": "A", "color": "#000000"}]})
http("PATCH", "/task-fields/${tier}", header=ALL, body={"expected_version": "${tier_v}",
                                                         "options": [{"id": "${gold}"}]})
http("PATCH", "/task-fields/${tier}", header=ALL,
     body={"expected_version": "${tier_v}", "name": " Level ", "options": [{"id": "${gold}", "name": "Gold",
                                                                            "color": "#ffd700"}]},
     capture={"tier_v2": "/version"})
http("PATCH", "/task-fields/${done}", header=ALL, body={"expected_version": "${done_v}", "name": "Finished"})
http("PATCH", "/task-fields/${done}", header=M, body={"expected_version": "${done_v}", "name": "Finished"})
http("PATCH", "/task-fields/" + MISSING, header=ALL, body={"expected_version": 0})
http("PATCH", "/task-fields/nope", header=ALL, body={"expected_version": 0})
# Project fields.
http("GET", "/projects/${pa}/fields", header=R)
http("GET", "/projects/${pb}/fields", header=R)
http("GET", "/projects/nope/fields", header=R)
http("PUT", "/projects/${pa}/fields", header=R, body={"field_ids": []})
http("PUT", "/projects/${pb}/fields", body={"field_ids": ["${size}"]})
http("PUT", "/projects/${pa}/fields", body={"field_ids": ["${size}", "${size}"]})
http("PUT", "/projects/${pa}/fields", body={"field_ids": [MISSING]})
http("PUT", "/projects/${pa}/fields", body={"field_ids": ["nope"]})
http("PUT", "/projects/${pa}/fields", body={"field_ids": ["${tier}", "${size}", "${link}"]})
http("PUT", "/projects/${pb}/fields", header=ALL, body={"field_ids": ["${size}", "${done}"]})
http("GET", "/task-fields", header=W)
http("GET", "/task-fields", header=ALL)
http("GET", "/projects/${pa}/fields", header=ALL)
# Values.
http("GET", "/tasks/${f1}/fields", header=R)
http("GET", "/tasks/${fb}/fields", header=R)
http("GET", "/tasks/${f1_ident}/fields", header=DOCS)
http("PUT", "/tasks/${f1}/fields/${size}", header=R, body={"value": 3})
http("PUT", "/tasks/${f1}/fields/${size}", body={})
http("PUT", "/tasks/${f1}/fields/${size}", body={"value": "three"})
http("PUT", "/tasks/${f1}/fields/${done}", body={"value": True})
http("PUT", "/tasks/${fb}/fields/${size}", body={"value": 3})
http("PUT", "/tasks/${f1}/fields/nope", body={"value": 3})
http("PUT", "/tasks/${f1}/fields/" + MISSING, body={"value": 3})
http("PUT", "/tasks/${f1}/fields/${size}", body={"value": 3.5})
http("PUT", "/tasks/${f1_ident}/fields/${tier}", body={"value": "${gold}"})
http("PUT", "/tasks/${f1}/fields/${link}", body={"value": "https://example.com/a"})
http("PUT", "/tasks/${f1}/fields/${size}", body={"value": None})
http("GET", "/tasks/${f1}/fields", header=W)
http("DELETE", "/task-fields/${size}?expected_version=${size_v}")
http("DELETE", "/task-fields/${size}", header=ALL)
http("DELETE", "/task-fields/${size}?expected_version=99", header=ALL)
http("DELETE", "/task-fields/${done}?expected_version=${done_v}", header=M)
http("DELETE", "/task-fields/${link}?expected_version=0", header=ALL)
http("DELETE", "/task-fields/${link}?expected_version=0", header=ALL)
# Saved views.
FILTER_A = {"op": "and", "children": [{"field": "project", "operator": "is", "value": ["${pa}"]}]}
FILTER_B = {"op": "or", "children": [{"op": "and", "children": [
    {"field": "project", "operator": "is", "value": ["${pa}", "${pb}"]}]}]}
FILTER_X = {"op": "and", "children": [{"field": "project", "operator": "is", "value": [5]}]}
DISPLAY = {"layout": "board", "group_by": "status", "sub_group_by": "none", "order_by": "manual",
           "order_direction": "asc", "properties": ["id", "status"], "show_completed": "all",
           "show_empty_groups": False}


def state(flt):
    return {"filter": flt, "display": DISPLAY}


each("GET", "/views", [W, R, SA, DOCS, NONE])
http("GET", "/views", header=RD)
each("POST", "/views", [R, SA], {"name": "Mine", "visibility": "personal", "state": state(FILTER_A)})
http("POST", "/views", body={"name": "Mine", "visibility": "secret", "state": state(FILTER_A)})
http("POST", "/views", body={"name": "Mine", "visibility": "personal"})
http("POST", "/views", body={"name": "Mine", "visibility": "personal",
                             "state": {"filter": {"op": "xor", "children": []}, "display": DISPLAY}})
http("POST", "/views", body={"name": "Both", "visibility": "personal", "state": state(FILTER_B)})
http("POST", "/views", body={"name": "Odd", "visibility": "personal", "state": state(FILTER_X)})
http("POST", "/views", body={"name": "", "visibility": "personal", "state": state(FILTER_A)})
http("POST", "/views", body={"name": "Mine", "visibility": "personal", "state": state(FILTER_A),
                             "icon": "no spaces!"})
http("POST", "/views", body={"name": "Mine", "visibility": "personal", "state": state(FILTER_A), "color": "red"})
http("POST", "/views", body={"name": "Mine", "visibility": "personal", "state": state(FILTER_A),
                             "description": "d" * 501})
http("POST", "/views", body={"name": "Mine", "visibility": "personal", "state": state(FILTER_A),
                             "icon": "star", "color": "#112233", "description": "Mine only"},
     capture={"v1": "/id", "v1_v": "/version"})
http("POST", "/views", header=ALL, body={"name": "Both", "visibility": "workspace", "state": state(FILTER_B)},
     capture={"v2": "/id", "v2_v": "/version"})
http("POST", "/views", header=ALL, body={"name": "All", "visibility": "workspace",
                                         "state": state({"op": "and", "children": []})},
     capture={"v3": "/id", "v3_v": "/version"})
http("POST", "/views", header=M, body={"name": "Members", "visibility": "workspace", "state": state(FILTER_A)},
     capture={"v4": "/id", "v4_v": "/version"})
each("GET", "/views", [W, ALL, M])
http("GET", "/views/${v1}", header=R)
http("GET", "/views/${v2}", header=R)
http("GET", "/views/${v2}", header=ALL)
http("GET", "/views/nope", header=R)
http("GET", "/views/" + MISSING, header=R)
http("GET", "/views/${v1}", header=SA)
http("PATCH", "/views/${v2}", body={"expected_version": "${v2_v}", "name": "X"})
http("PATCH", "/views/${v1}", body={"expected_version": "${v1_v}", "state": state(FILTER_B)})
http("PATCH", "/views/${v1}", body={"expected_version": 77, "name": "Late"})
http("PATCH", "/views/${v4}", body={"expected_version": "${v4_v}", "name": "Taken"})
http("PATCH", "/views/${v4}", body={"expected_version": "${v4_v}", "visibility": "personal"})
http("PATCH", "/views/${v1}", body={"expected_version": "${v1_v}", "name": " Renamed ", "icon": None,
                                    "color": None, "description": ""}, capture={"v1_v2": "/version"})
http("PATCH", "/views/${v1}", body={"expected_version": "${v1_v2}", "visibility": "workspace",
                                    "state": state(FILTER_A), "icon": "list"}, capture={"v1_v3": "/version"})
http("PATCH", "/views/${v1}", header=R, body={"expected_version": "${v1_v3}"})
# Favorites.
http("PUT", "/views/${v2}/favorite", header=ALL)
http("PUT", "/views/${v3}/favorite", header=ALL)
http("PUT", "/views/${v1}/favorite", header=ALL)
http("PUT", "/views/${v1}/favorite", header=ALL)
http("PUT", "/views/${v2}/favorite")
http("PUT", "/views/${v1}/favorite", header=R)
http("PUT", "/views/${v1}/favorite", header=SA)
http("PUT", "/views/nope/favorite", header=ALL)
http("GET", "/views", header=W)
http("PUT", "/view-favorites/order", body={"view_ids": ["${v1}", "${v3}"]})
http("PUT", "/view-favorites/order", body={"view_ids": ["${v3}", "${v1}", "${v2}"]})
http("PUT", "/view-favorites/order", body={"view_ids": ["${v3}", "${v3}"]})
http("PUT", "/view-favorites/order", header=ALL, body={"view_ids": ["${v1}", "${v2}"]})
http("PUT", "/view-favorites/order", header=ALL, body={"view_ids": ["nope"]})
http("PUT", "/view-favorites/order", header=ALL, body={"view_ids": ["${v1}", "${v3}", "${v2}"]})
http("PUT", "/view-favorites/order", header=W, body={"view_ids": ["${v3}", "${v1}"]})
http("GET", "/views", header=ALL)
http("PUT", "/view-favorites/order", header=SA, body={"view_ids": []})
http("PUT", "/view-favorites/order", header=R, body={"view_ids": []})
http("DELETE", "/views/${v2}/favorite", header=W)
http("DELETE", "/views/${v2}/favorite", header=ALL)
http("DELETE", "/views/${v2}/favorite", header=ALL)
http("GET", "/views", header=ALL)
http("DELETE", "/views/${v2}", header=W)
http("DELETE", "/views/${v4}", header=W)
http("DELETE", "/views/${v4}", header=M)
http("DELETE", "/views/${v1}", header=R)
http("DELETE", "/views/${v1}")
http("DELETE", "/views/${v1}")
write("d8a-planning-fields-views")

# ---- relations, time entries, notifications ----

http("GET", "/projects/${pa}/statuses", header=ALL, capture={"st_s0": "/items/0/id"})
http("GET", "/projects/${pb}/statuses", header=ALL, capture={"pb_s0": "/items/0/id"})
task("r1", "Blocker")
task("r2", "Blocked")
task("r3", "Related")
task("rb", "Elsewhere", project="${pb}", status="${pb_s0}")
each("GET", "/tasks/${r1}/relations", [R, DOCS, NONE])
http("GET", "/tasks/${rb}/relations", header=R)
http("GET", "/tasks/BAD/relations", header=R)
http("POST", "/tasks/${r1}/relations", header=R, body={"type": "blocks", "task_id": "${r2}"})
http("POST", "/tasks/${r1}/relations", body={"type": "duplicates", "task_id": "${r2}"})
http("POST", "/tasks/${r1}/relations", body={"type": "blocks"})
http("POST", "/tasks/${r1}/relations", body={"type": "blocks", "task_id": "${rb}"})
http("POST", "/tasks/${r1}/relations", body={"type": "blocks", "task_id": "NOPE-3"})
http("POST", "/tasks/${rb}/relations", body={"type": "blocks", "task_id": "${r1}"})
http("POST", "/tasks/${r1}/relations", body={"type": "blocks", "task_id": "${r1}"})
http("POST", "/tasks/${r1}/relations", body={"type": "blocks", "task_id": "${r2_ident}"}, capture={"rel1": "/id"})
http("POST", "/tasks/${r1_ident}/relations", body={"type": "related", "task_id": "${r3}"}, capture={"rel2": "/id"})
http("POST", "/tasks/${r3}/relations", body={"type": "blocked_by", "task_id": "${r1}"}, capture={"rel3": "/id"})
http("POST", "/tasks/${r1}/relations", header=ALL, body={"type": "related", "task_id": "${rb}"},
     capture={"relb": "/id"})
http("GET", "/tasks/${r1}/relations", header=R)
http("GET", "/tasks/${r1}/relations", header=ALL)
http("GET", "/tasks/${r2}/relations", header=R)
http("DELETE", "/tasks/${r1}/relations/${relb}")
http("DELETE", "/tasks/${r1}/relations/nope")
http("DELETE", "/tasks/${r1}/relations/" + MISSING)
http("DELETE", "/tasks/${r1}/relations/${rel1}", header=R)
http("DELETE", "/tasks/${r2}/relations/${rel1}")
http("DELETE", "/tasks/${r1}/relations/${rel1}")
http("GET", "/tasks/${r1}/relations", header=R)
# Time entries.
http("GET", "/tasks/${r1}/time-entries", header=R)
http("POST", "/tasks/${r1}/time-entries", body={"minutes": 30})
http("POST", "/task-fields", header=ALL, body={"name": "Time", "kind": "time_tracking"})
each("GET", "/tasks/${r1}/time-entries", [R, DOCS, NONE])
http("GET", "/tasks/${rb}/time-entries", header=R)
http("POST", "/tasks/${r1}/time-entries", header=R, body={"minutes": 30})
http("POST", "/tasks/${r1}/time-entries", body={})
http("POST", "/tasks/${r1}/time-entries", body={"minutes": -1})
http("POST", "/tasks/${r1}/time-entries", body={"minutes": 0})
http("POST", "/tasks/${r1}/time-entries", body={"minutes": 30, "worked_on": "yesterday"})
http("POST", "/tasks/${r1}/time-entries", body={"minutes": 30, "user_id": MISSING})
http("POST", "/tasks/${r1}/time-entries", header=SA, body={"minutes": 30})
http("POST", "/tasks/${r1}/time-entries", header=SA, body={"minutes": 15, "user_id": "${member}", "note": "Robot",
                                                           "billable": True}, capture={"te_sa": "/id"})
http("POST", "/tasks/${rb}/time-entries", body={"minutes": 30})
http("POST", "/tasks/${r1_ident}/time-entries", body={"minutes": 45, "worked_on": "2026-12-01", "note": "Work"},
     capture={"te1": "/id", "te1_v": "/version"})
http("POST", "/tasks/${r1}/time-entries", header={**W, "idempotency-key": "d8ab-time-1"}, body={"minutes": 5},
     capture={"te2": "/id"})
http("POST", "/tasks/${r1}/time-entries", header={**W, "idempotency-key": "d8ab-time-1"}, body={"minutes": 5})
http("POST", "/tasks/${r1}/time-entries", header={**W, "idempotency-key": "d8ab-time-1"}, body={"minutes": 6})
http("GET", "/tasks/${r1}/time-entries", header=R)
http("PATCH", "/time-entries/${te1}", header=R, body={"minutes": 50})
http("PATCH", "/time-entries/nope", body={"minutes": 50})
http("PATCH", "/time-entries/" + MISSING, body={"minutes": 50})
http("PATCH", "/time-entries/${te1}", body={"minutes": 50, "extra": 1})
http("PATCH", "/time-entries/${te1}", body={"minutes": 50, "expected_version": 99})
http("PATCH", "/time-entries/${te1}", body={"minutes": 0})
http("PATCH", "/time-entries/${te1}", body={"minutes": 50, "billable": True, "note": "More",
                                            "expected_version": "${te1_v}"})
http("PATCH", "/time-entries/${te1}", body={"worked_on": "2026-11-30", "user_id": "${member}"})
http("PATCH", "/time-entries/${te_sa}", header=M, body={"minutes": 20})
http("DELETE", "/time-entries/${te2}", header=R)
http("DELETE", "/time-entries/nope")
http("DELETE", "/time-entries/${te2}")
http("DELETE", "/time-entries/${te2}")
http("DELETE", "/time-entries/${te_sa}", header=SA)
# Notifications: the member assigns tasks to the owner and mentions them.
http("GET", "/api/public/v1/me", header=ALL, capture={"owner": "/user/id"})
task("n1", "Assigned in pa", header=M, extra={"assignee_ids": ["${owner}"]})
task("n2", "Assigned in pb", project="${pb}", status="${pb_s0}", header=M, extra={"assignee_ids": ["${owner}"]})
task("n3", "Assigned again", header=M, extra={"assignee_ids": ["${owner}"]})
each("GET", "/notifications", [W, R, RD, ALL, NONE])
http("GET", "/notifications", header=SA)
http("GET", "/notifications", header=DOCS)
http("GET", "/notifications?unread=true", header=W)
http("GET", "/notifications?unread=yes", header=W)
http("GET", "/notifications?limit=0", header=W)
http("GET", "/notifications?limit=1", header=W, capture={"ncur": "/next_cursor", "nid": "/items/0/id"})
http("GET", "/notifications?limit=1&cursor=${ncur}", header=W)
http("GET", "/notifications?cursor=bad", header=W)
http("GET", "/notifications?other=1", header=W)
http("GET", "/notifications?limit=1", header=ALL, capture={"nall": "/items/0/id"})
http("GET", "/notifications?limit=2", header=ALL, capture={"npb": "/items/1/id"})
http("POST", "/notifications/${nid}/read", header=R)
http("POST", "/notifications/${nid}/read", header=SA)
http("POST", "/notifications/nope/read")
http("POST", "/notifications/" + MISSING + "/read")
http("POST", "/notifications/${npb}/read")
http("POST", "/notifications/${nid}/read")
http("POST", "/notifications/${nid}/read")
http("GET", "/notifications?unread=true", header=ALL)
http("POST", "/notifications/read-all", header=R)
http("POST", "/notifications/read-all", header=SA)
http("POST", "/notifications/read-all")
http("POST", "/notifications/read-all")
http("GET", "/notifications?unread=true", header=ALL)
http("POST", "/notifications/read-all", header=ALL)
http("GET", "/notifications?unread=true", header=ALL)
write("d8a-planning-social")
