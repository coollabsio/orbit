#!/usr/bin/env python3
"""Writes d8a-import.json into the folder of this script: imports from other tools through the public REST API
(the cases of apps/server/tests/public_api_import.rs, with their error paths).

- tasks:import token rules: creation needs tasks:write, import fields need the scope, the creator must stay owner or
  admin (checked on each write), a member's or a read-only import token
- imported tasks: number, dates, creator, completed_at, assignees that get no notification, number conflicts
- external_id: repeated creates return the first task or comment (200), length rules, a trashed task keeps its id
- imported comments: author_id, author_name, dates, threads (parent_id of an imported comment), mentions
- setup writes: statuses, labels, project rename; relations between tasks of approved projects, duplicates

Base: d8a-import-prep.sh (sqlite or pg); it prints the --var flags. Tokens (all limited to project pa): tok_imp
(owner, read write import), tok_w (owner, read write), tok_adm (admin, read write import), tok_mi (member, read write
import), tok_sai (service account, read write import), tok_ri (owner, read import). Sessions: sess_owner, sess_admin.
task_b is a task of project pb, which no token is approved for.

    python3 d8a-import.py
"""
import json
import os
import re

P = "/api/public/v1/workspaces/${ws}"
WS = "/api/v1/workspaces/${ws}"
MISSING = "01a23dc1-0000-7000-8000-0000000000ff"  # a v7 id that names nothing


def bearer(name):
    return {"authorization": "Bearer ${%s}" % name}


IMP, W, ADM, MI, SAI, RI = (bearer(n) for n in ("tok_imp", "tok_w", "tok_adm", "tok_mi", "tok_sai", "tok_ri"))
OWNER, ADMIN = bearer("sess_owner"), bearer("sess_admin")
steps = []


def http(method, path, header=IMP, body=None, capture=None, raw=None, extra_header=None):
    step = {"kind": "http", "method": method,
            "path": path if path.startswith("/api/") else P + path}
    step["header"] = dict(header)
    step["header"].update(extra_header or {})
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


def task(var, title, header=IMP, status="${open}", extra=None):
    body = {"project_id": "${pa}", "status_id": status, "title": title}
    body.update(extra or {})
    http("POST", "/tasks", header=header, body=body,
         capture={var: "/id", var + "_v": "/version", var + "_ident": "/identifier"})


def new(title, header=IMP, status="${open}", **extra):
    body = {"project_id": "${pa}", "status_id": status, "title": title}
    body.update(extra)
    http("POST", "/tasks", header=header, body=body)


# Statuses of the seed project: Backlog, Todo, In Progress, Done, Cancelled, Duplicate.
http("GET", "/projects/${pa}/statuses", header=W,
     capture={"open": "/items/1/id", "started": "/items/2/id", "done": "/items/3/id", "cancelled": "/items/4/id",
              "dup": "/items/5/id"})

# ---- token rules ----
TOKENS = WS + "/api-tokens"
http("POST", TOKENS, header=OWNER, body={"name": "Read import", "scopes": ["tasks:read", "tasks:import"],
                                         "project_ids": ["${pa}"]})
http("POST", TOKENS, header=OWNER, body={"name": "Import only", "scopes": ["tasks:import"], "project_ids": ["${pa}"]})
http("POST", TOKENS, header=OWNER, body={"name": "Import", "scopes": ["tasks:write", "tasks:import"],
                                         "project_ids": ["${pa}"]}, capture={"new_imp": "/token"})
http("POST", TOKENS, header=ADMIN, body={"name": "Admin import", "scopes": ["tasks:write", "tasks:import"],
                                         "all_projects": True}, capture={"new_adm": "/token"})
new("Via new token", header=bearer("new_imp"), number=40)
new("Via new admin token", header=bearer("new_adm"), number=41)

# Import fields need tasks:import; each field alone.
for field, value in (("number", 7), ("external_id", "x:1"), ("created_at", "2024-01-01T00:00:00.000Z"),
                     ("updated_at", "2024-01-01T00:00:00.000Z"), ("completed_at", "2024-01-01T00:00:00.000Z"),
                     ("creator_id", "${member}")):
    new("Old", header=W, **{field: value})
new("Fine", header=W)
# Without tasks:write, a member's token, a service account.
new("Read import", header=RI, number=8)
http("GET", "/tasks?project_id=${pa}&limit=1", header=RI)
new("Member import", header=MI, number=9)
new("Member plain", header=MI)
http("GET", "/tasks?project_id=${pa}&limit=1", header=MI)
http("PATCH", "/projects/${pa}/labels/" + MISSING, header=MI, body={"expected_version": 0})
task("sa", "Service import", header=SAI, extra={"number": 10, "creator_id": "${member}",
                                                 "external_id": "sa:10"})
new("Service plain", header=SAI)

# An admin's import token stops writing when the admin becomes a member.
new("Old", header=ADM, number=7)
http("PATCH", WS + "/members/${admin_m}", header=OWNER, body={"role": "member", "expected_version": 0})
new("New", header=ADM)
http("GET", "/tasks?project_id=${pa}&limit=1", header=ADM)
http("POST", "/projects/${pa}/labels", header=ADM, body={"name": "Demoted"})
new("New", header=bearer("new_adm"))
http("POST", TOKENS, header=ADMIN, body={"name": "Late", "scopes": ["tasks:write", "tasks:import"],
                                         "all_projects": True})

# ---- imported tasks ----
task("plane", "From Plane", status="${done}", extra={
    "assignee_ids": ["${member}"], "number": 166, "creator_id": "${member}",
    "created_at": "2024-01-02T03:04:05.000Z", "updated_at": "2024-02-03T04:05:06.000Z",
    "completed_at": "2024-02-01T00:00:00.000Z"})
http("GET", "/tasks/${plane}")
http("GET", "/tasks/GEN-166")
new("Again", number=166)
new("Next")
new("Cancelled with time", status="${cancelled}", completed_at="2024-03-01T00:00:00.000Z")
new("Open with completed_at", completed_at="2024-03-01T00:00:00.000Z")
new("Done without time", status="${done}")
new("Done created only", status="${done}", created_at="2020-01-01T00:00:00.000Z")
new("Only created", created_at="2021-06-01T12:00:00.000Z")
new("Equal dates", created_at="2021-06-01T12:00:00.000Z", updated_at="2021-06-01T12:00:00.000Z")
new("Bad order", created_at="2024-02-01T00:00:00.000Z", updated_at="2024-01-01T00:00:00.000Z")
new("Updated only", updated_at="2024-01-01T00:00:00.000Z")
new("Bad time", created_at="yesterday")
new("Offset time", created_at="2024-01-02T05:04:05+02:00")
new("Guest creator", creator_id="${guest}")
new("Unknown creator", creator_id=MISSING)
new("Bad creator", creator_id="nope")
new("Admin creator", creator_id="${admin}")
for number in (0, -1, 2147483647, 2147483648, "12"):
    new("Number %s" % number, number=number)
new("Number null", number=None)
new("Big number next")
new("Other project", number=500, external_id="x:pb")
http("POST", "/tasks", body={"project_id": "${pb}", "status_id": "${open}", "title": "Hidden", "number": 5})
new("", number=600)
new("Bad priority", number=601, priority="urgent!")
new("Guest assignee", number=602, assignee_ids=["${guest}"])

# ---- external ids ----
task("once", "Once", extra={"external_id": "plane:abc"})
new("Once", external_id="plane:abc")
new("Changed title", status="${done}", external_id="plane:abc", number=999)
new("Same id, other token", header=SAI, external_id="plane:abc")
new("Same id, bad time", external_id="plane:abc", created_at="2024-02-01T00:00:00.000Z",
    updated_at="2024-01-01T00:00:00.000Z")
new("Same id, bad number", external_id="plane:abc", number=0)
new("Same id, no write", header=RI, external_id="plane:abc")
for value in ("", "   ", "e" * 200, "e" * 201, "é" * 200, "é" * 201, " padded "):
    new("External %d" % len(value), external_id=value)
new("Case", external_id="PLANE:ABC")
http("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${open}", "title": "Keyed",
                             "external_id": "plane:key"}, extra_header={"idempotency-key": "imp-1"})
http("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${open}", "title": "Keyed",
                             "external_id": "plane:key"}, extra_header={"idempotency-key": "imp-1"})
http("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${open}", "title": "Keyed",
                             "external_id": "plane:key"}, extra_header={"idempotency-key": "imp-2"})

C1 = "/tasks/${once}/comments"
http("POST", C1, body={"body": "Hi", "external_id": "plane:c1"}, capture={"c1": "/id"})
http("POST", C1, body={"body": "Hi", "external_id": "plane:c1"})
http("POST", C1, body={"body": "Other body", "external_id": "plane:c1", "author_id": "${member}"})
http("POST", "/tasks/${plane}/comments", body={"body": "Hi", "external_id": "plane:c1"})
http("POST", C1, body={"body": "Shared with a task id", "external_id": "plane:abc"})
http("POST", C1, body={"body": "Long", "external_id": "c" * 201})
http("POST", C1, body={"body": "Blank", "external_id": " "})
http("POST", C1, header=W, body={"body": "No scope", "external_id": "plane:c9"})
http("GET", C1)
http("GET", "/tasks/${once}")

# A task in the trash keeps its id.
http("DELETE", "/tasks/${once}?expected_version=${once_v}")
new("Once", external_id="plane:abc")
http("POST", C1, body={"body": "Hi", "external_id": "plane:c1"})
http("POST", "/tasks/${plane}/comments", body={"body": "Moved", "external_id": "plane:c1"})
new("Service again", header=SAI, external_id="sa:10")

# ---- imported comments ----
task("talk", "Talk")
C = "/tasks/${talk}/comments"
http("POST", C, body={"body": "First", "author_id": "${member}", "created_at": "2023-05-06T07:08:09.000Z",
                      "external_id": "plane:first"}, capture={"first": "/id"})
http("POST", C, body={"body": "Reply", "author_name": "Ada *Lovelace*", "parent_id": "${first}",
                      "external_id": "plane:reply"}, capture={"reply": "/id"})
http("POST", C, body={"body": "Reply to reply", "parent_id": "${reply}"})
http("POST", C, body={"body": "  Edited  ", "author_id": "${admin}", "created_at": "2023-05-06T07:08:09.000Z",
                      "updated_at": "2023-06-06T07:08:09.000Z", "parent_id": "${first}"})
http("POST", C, body={"body": "Both", "author_name": "Ada", "author_id": "${member}"})
http("POST", C, body={"body": "Guest", "author_id": "${guest}"})
http("POST", C, body={"body": "Unknown", "author_id": MISSING})
http("POST", C, body={"body": "Bad", "author_id": "nope"})
http("POST", C, body={"body": "Name", "author_name": "   "})
http("POST", C, body={"body": "Name", "author_name": "n" * 200})
http("POST", C, body={"body": "Name", "author_name": "n" * 201})
http("POST", C, body={"body": "Name", "author_name": "Line\r\nbreak [x](y) _a_ `b` #h"})
http("POST", C, body={"body": "Order", "created_at": "2023-05-06T07:08:09.000Z",
                      "updated_at": "2023-05-05T07:08:09.000Z"})
http("POST", C, body={"body": "Updated only", "updated_at": "2023-05-05T07:08:09.000Z"})
http("POST", C, body={"body": "Mention", "mentioned_user_ids": ["${member}"]})
http("POST", C, header=SAI, body={"body": "Mention", "mentioned_user_ids": ["${member}"]})
http("POST", C, header=W, body={"body": "Mention @Member", "mentioned_user_ids": ["${member}"]})
http("POST", C, header=W, body={"body": "Author", "author_id": "${member}"})
http("POST", C, header=W, body={"body": "Name", "author_name": "Ada"})
http("POST", C, header=W, body={"body": "Dated", "created_at": "2023-05-06T07:08:09.000Z"})
http("POST", C, body={"body": "Missing parent", "parent_id": MISSING})
http("POST", C, body={"body": "Parent of another task", "parent_id": "${c1}"})
http("POST", C, body={"body": "   ", "author_name": "Ada"})
http("POST", C, body={"body": "Bogus", "bogus": 1})
http("POST", C, header=MI, body={"body": "Member import", "author_id": "${member}"})
http("POST", C, header=SAI, body={"body": "Service import", "author_id": "${member}", "external_id": "sa:c"})
http("POST", "/tasks/${task_b}/comments", body={"body": "Hidden", "external_id": "x:hidden"})
http("POST", "/tasks/GEN-166/comments", body={"body": "By identifier", "author_name": "Grace"})
http("GET", C)
http("GET", "/tasks/${talk}")

# ---- setup writes (tasks:write) ----
PR = "/projects/${pa}"
http("POST", PR + "/statuses", header=W, body={"name": "In review", "category": "started"},
     capture={"rev": "/id", "rev_v": "/version"})
http("PATCH", PR + "/statuses/${rev}", header=W,
     body={"expected_version": "${rev_v}", "name": "Review", "category": "completed"})
http("PATCH", PR + "/statuses/${rev}", header=W, body={"expected_version": "${rev_v}", "name": "Stale"})
http("POST", PR + "/statuses", header=W, body={"name": "Dup", "category": "duplicate"})
http("POST", PR + "/statuses", body={"name": "Imported", "category": "cancelled"})
http("POST", PR + "/statuses", header=MI, body={"name": "Member", "category": "cancelled"})
http("POST", PR + "/labels", header=W, body={"name": "Bug", "color": "#EB5757"},
     capture={"bug": "/id", "bug_v": "/version"})
http("POST", PR + "/labels", header=W, body={"name": "Bug"})
http("POST", PR + "/labels", header=W, body={"name": "bug"})
http("PATCH", PR + "/labels/${bug}", header=W, body={"expected_version": "${bug_v}", "name": "Defect"})
http("PATCH", PR + "/labels/${bug}", header=W, body={"expected_version": "${bug_v}", "name": "Stale"})
http("POST", PR + "/labels", body={"name": "Imported"})
http("GET", "/projects", header=W, capture={"pa_v": "/items/0/version"})
http("PATCH", PR, header=W, body={"expected_version": "${pa_v}", "name": "Platform"})
http("PATCH", PR, header=W, body={"expected_version": "${pa_v}", "name": "Stale"})
http("POST", "/projects/${pb}/labels", header=W, body={"name": "X"})
http("POST", "/projects/${pb}/statuses", header=W, body={"name": "X", "category": "started"})
http("PATCH", "/projects/${pb}", header=W, body={"expected_version": 0, "name": "X"})

# ---- relations ----
task("blocker", "Blocker", header=W)
task("blocked", "Blocked", header=W)
task("copy", "Copy", header=W)
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "blocks", "task_id": "${blocked}"},
     capture={"rel": "/id"})
http("GET", "/tasks/${blocked}/relations", header=W)
http("GET", "/tasks/${blocker}/relations", header=W)
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "blocks", "task_id": "${blocked}"})
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "related", "task_id": "${task_b}"})
http("POST", "/tasks/${task_b}/relations", header=W, body={"type": "related", "task_id": "${blocker}"})
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "related", "task_id": "${blocker}"})
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "nope", "task_id": "${blocked}"})
http("POST", "/tasks/${blocker}/relations", header=W, body={"type": "related", "task_id": MISSING})
http("POST", "/tasks/${blocker}/relations", body={"type": "related", "task_id": "${plane}"})
http("POST", "/tasks/${blocker}/relations", header=MI, body={"type": "related", "task_id": "${talk}"})
http("DELETE", "/tasks/${blocker}/relations/${rel}", header=W)
http("DELETE", "/tasks/${blocker}/relations/${rel}", header=W)
http("GET", "/tasks/${copy}", header=W, capture={"copy_v2": "/version"})
http("PATCH", "/tasks/${copy}", header=W, body={"expected_version": "${copy_v2}", "duplicate_of_id": "${blocker}"})
http("GET", "/tasks/${copy}/relations", header=W)
http("PATCH", "/tasks/${blocked}", header=W, body={"expected_version": "${blocked_v}", "duplicate_of_id": "${task_b}"})

# ---- updates by an import token: no sub-issue automation, no notifications ----
for prefix, header in (("i", IMP), ("w", W)):
    task(prefix + "par", "Parent " + prefix, header=W)
    task(prefix + "kid", "Kid " + prefix, header=W, extra={"parent_task_id": "${%spar}" % prefix})
    http("PATCH", "/tasks/${%skid}" % prefix, header=header,
         body={"expected_version": "${%skid_v}" % prefix, "status_id": "${done}", "assignee_ids": ["${member}"]})
    http("GET", "/tasks/${%spar}" % prefix, header=W)
    task(prefix + "b1", "Bulk " + prefix, header=W)
    task(prefix + "b2", "Bulk kid " + prefix, header=W, extra={"parent_task_id": "${%sb1}" % prefix})
    http("POST", "/tasks/bulk", header=header, body={"updates": [
        {"task": "${%sb2}" % prefix, "expected_version": "${%sb2_v}" % prefix, "status_id": "${done}",
         "assignee_ids": ["${member}"]}]})
    http("GET", "/tasks/${%sb1}" % prefix, header=W)
http("PATCH", "/tasks/${plane}", body={"expected_version": "${plane_v}", "number": 5})
http("PATCH", "/tasks/${plane}", body={"expected_version": "${plane_v}", "external_id": "x"})
http("GET", "/tasks?project_id=${pa}&limit=100", header=W)

# Nobody was notified of the imports.
http("GET", WS + "/notifications", header=OWNER)

here = os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(here, "d8a-import.json"), "w") as out:
    json.dump({"version": 1, "name": "d8a-import", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
              out, indent=1, ensure_ascii=False)
    out.write("\n")
print(len(steps), "steps")
