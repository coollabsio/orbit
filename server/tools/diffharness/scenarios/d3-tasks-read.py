#!/usr/bin/env python3
"""Writes d3-tasks-read.json: the task reads that d3-filter.json does not cover.

GET /tasks/{id} by id and identifier (aliases, ancestors, scope), the task trash and its preview, a task's
activity, and GET /tasks pages, cursors and errors. Base: d3-tasks-read-prep.sh (sqlite or pg), which plants
tasks with fixed ids and times, so every cursor is the same bytes on both sides. The scenario writes nothing.

    python3 d3-tasks-read.py > d3-tasks-read.json
"""
import json
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
USERS = [OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, None]
T = "/api/v1/workspaces/${ws}/tasks"
P = "01a23dc1-0000-7000-8000-00000000e"
UNKNOWN = "0190f5b4-7c1e-7a3b-8c4d-5e6f7a8b9c0d"
steps = []


def http(method, path, header=OWNER, body=None, capture=None):
    step = {"kind": "http", "method": method, "path": path}
    if header is not None:
        step["header"] = header
    if body is not None:
        step["json"] = body
    if capture:
        step["capture"] = capture
    steps.append(step)


def task(n):
    return P + str(n)


# ---- GET /tasks/{task_id}: id or identifier ------------------------------------------------------
for ref in [task(101), "RD-1", "rd-3", "Rd-4", "%20rd-2%20", "GEN-77", "gen-77", "GEN-1", "RD-10", "HID-1", task(113)]:
    http("GET", T + "/" + ref)
for ref in ["RD-99", "RD-0", "RD-01", "NOPE-1", "not-a-task", "2", "RD-", "-1", "RD-6", "GONE-1", task(106),
            task(112), task(109), UNKNOWN, "01A23DC1-0000-7000-8000-00000000E101", "RD-9223372036854775808"]:
    http("GET", T + "/" + ref)
for header in USERS:
    http("GET", T + "/RD-4", header=header)
    http("GET", T + "/HID-1", header=header)
    http("GET", T + "/RD-10", header=header)
http("GET", "/api/v1/workspaces/nope/tasks/RD-1")

# ---- the task trash -----------------------------------------------------------------------------
for header in USERS:
    http("GET", T + "/trash", header=header)
http("GET", T + "/trash?limit=2", capture={"trash_1": "/next_cursor"})
http("GET", T + "/trash?limit=2&cursor=${trash_1}", capture={"trash_2": "/next_cursor"})
http("GET", T + "/trash?limit=2&cursor=${trash_2}")
http("GET", T + "/trash?limit=1&cursor=${trash_1}", header=MEMBER)
for params in ["?limit=0", "?limit=1000", "?limit=-1", "?limit=abc", "?cursor=zz", "?cursor=00", "?other=1",
               "?limit=1&limit=2"]:
    http("GET", T + "/trash" + params)
http("GET", "/api/v1/workspaces/nope/tasks/trash")

# ---- a trashed task's preview -------------------------------------------------------------------
for n in [106, 107, 108, 111, 112, 101, 109, 113]:
    http("GET", T + "/trash/" + task(n))
for header in USERS:
    http("GET", T + "/trash/" + task(106), header=header)
    http("GET", T + "/trash/" + task(111), header=header)
for ref in ["RD-6", "nope", UNKNOWN]:
    http("GET", T + "/trash/" + ref)

# ---- a task's activity --------------------------------------------------------------------------
http("GET", T + "/" + task(101) + "/activity")
http("GET", T + "/" + task(101) + "/activity?limit=2", capture={"act_1": "/next_cursor"})
http("GET", T + "/" + task(101) + "/activity?limit=2&cursor=${act_1}")
http("GET", T + "/" + task(102) + "/activity?cursor=${act_1}")
for params in ["?limit=0", "?limit=500", "?cursor=nope", "?cursor=" + UNKNOWN, "?limit=x", "?page=2"]:
    http("GET", T + "/" + task(101) + "/activity" + params)
for header in USERS:
    http("GET", T + "/" + task(110) + "/activity", header=header)
    http("GET", T + "/" + task(101) + "/activity?limit=1", header=header)
for ref in ["RD-1", task(106), task(112), UNKNOWN, "nope"]:
    http("GET", T + "/" + ref + "/activity")

# ---- GET /tasks: pages, scope and errors ----------------------------------------------------------
for params in ["?sort=title&limit=3", "?sort=priority&order=desc&limit=3", "?sort=due_date&limit=3",
               "?sort=due_date&order=desc&limit=3", "?sort=estimate&limit=3", "?sort=estimate&order=desc&limit=3",
               "?sort=created_at&order=desc&limit=3", "?sort=updated_at&limit=3", "?limit=3"]:
    http("GET", T + params, capture={"c1": "/next_cursor"})
    http("GET", T + params + "&cursor=${c1}", capture={"c2": "/next_cursor"})
    http("GET", T + params + "&cursor=${c2}")
http("GET", T + "?sort=title&limit=2", capture={"title_cur": "/next_cursor"})
for params in ["?sort=title&order=desc&cursor=${title_cur}", "?sort=title&priority=low&cursor=${title_cur}",
               "?sort=title&parent_task_id=" + task(103) + "&cursor=${title_cur}", "?cursor=${title_cur}",
               "?sort=title&limit=2&cursor=${title_cur}"]:
    http("GET", T + params)
http("GET", T + "?sort=title&limit=2&cursor=${title_cur}", header=MEMBER)
http("GET", T + "?sort=title&limit=2&cursor=${trash_1}")
for params in ["?project_id=" + task("001"), "?project_id=" + task("004"), "?project_id=" + task("006"),
               "?status_id=" + task("003"), "?parent_task_id=" + task(103), "?parent_task_id=" + task(110),
               "?parent_task_id=" + task(106), "?label_id=" + task("008"), "?search=rd-1", "?search=RD-10",
               "?search=Trashed", "?search=%25", "?search=_", "?view=overdue", "?view=due_soon",
               "?view=current_week", "?view=my_week", "?view=mine", "?assignee_id=" + UNKNOWN,
               "?unassigned=true&project_id=" + task("001"), "?unassigned=false", "?limit=0", "?limit=101",
               "?limit=18446744073709551616", "?project_id=nope", "?status_id=" + UNKNOWN,
               "?limit=1&limit=2", "?parent_task_id=", "?search=" + "%C3%A9" * 200, "?search=" + "%C3%A9" * 101]:
    http("GET", T + params)
for header in USERS:
    http("GET", T, header=header)
    http("GET", T + "?view=mine", header=header)
    http("GET", T + "?view=my_week&assignee_id=" + UNKNOWN, header=header)

# ---- POST /tasks/query: scope, hidden sub-issues, defaults --------------------------------------
EMPTY = {"op": "and", "children": []}


def query(header=OWNER, **extra):
    body = {"filter": EMPTY, "order_by": "manual", "order_direction": "asc", "show_completed": "all"}
    body.update(extra)
    http("POST", T + "/query", header=header, body=body)


for header in USERS:
    query(header=header, sub_issues="hidden")
    query(header=header, sub_issues="flat", parent_task_id=task(110))
query(parent_task_id=task(103), sub_issues="hidden")
query(show_completed="none", limit=3)
query(order_by="title", order_direction="desc", limit=2)
query(order_by="manual", order_direction="desc", limit=2)
query(limit=0)
query(limit=None)
query(cursor=None, parent_task_id=None, order_field_id=None)
query(order_by="custom_field")
query(order_by="custom_field", order_field_id=UNKNOWN)
query(order_by="custom_field", order_field_id="nope")
query(order_by="title", order_field_id="nope")
query(cursor="${title_cur}")
query(filter=None)
query(filter=[])
query(filter={"op": "xor", "children": []})
query(filter={"op": "and", "children": [{"field": "project", "operator": "is", "value": ["nope"]}]})
query(sub_issues="deep")
query(sub_issues=None)
query(limit=-1)
query(limit=1.5)
http("POST", T + "/query", body={"order_by": "manual", "order_direction": "asc", "show_completed": "all"})
http("POST", T + "/query", header=None, body={"filter": EMPTY, "order_by": "manual", "order_direction": "asc",
                                               "show_completed": "all", "bogus": 1})
http("POST", T + "/query", header=None, body={"filter": EMPTY, "order_by": "manual", "order_direction": "asc",
                                               "show_completed": "all"})

json.dump({"version": 1, "name": "d3-tasks-read", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
          sys.stdout, indent=1, ensure_ascii=False)
sys.stdout.write("\n")
