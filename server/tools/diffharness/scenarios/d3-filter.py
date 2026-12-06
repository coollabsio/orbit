#!/usr/bin/env python3
"""Writes d3-filter.json: the task filter language through GET /tasks and POST /tasks/query.

Base: d3-prep.sh (sqlite or pg). The scenario makes its own data in the first project with D3 routes
(labels, a milestone, cycles, task fields and values, tasks and sub-issues), then sends many filters,
orders, pages and invalid requests. Dates are fixed and far from now, so both sides agree on every day.

Pages end on the seed task (a base id), so their cursors are the same bytes on both sides: a cursor
holds the SHA-256 of the serialized filter tree, which checks that both servers serialize it alike.

    python3 d3-filter.py > d3-filter.json
"""
import json
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
WS = "/api/v1/workspaces/${ws}"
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


def cond(field, operator, value=None, field_id=None):
    node = {"field": field, "operator": operator}
    if field_id is not None:
        node["field_id"] = field_id
    if value is not None:
        node["value"] = value
    return node


def group(*children, op="and"):
    return {"op": op, "children": list(children)}


def query(filter_, order_by="title", direction="asc", show="all", header=OWNER, **extra):
    body = {"filter": filter_, "order_by": order_by, "order_direction": direction, "show_completed": show}
    body.update(extra)
    http("POST", WS + "/tasks/query", header=header, body=body)


def only(field, operator, value=None):
    query(group(cond(field, operator, value)))


# ---- data ----------------------------------------------------------------------------------------
http("GET", WS + "/projects?limit=100", capture={"project": "/items/0/id"})
P = WS + "/projects/${project}"
http("GET", P + "/statuses", capture={
    "s_backlog": "/items/0/id", "s_todo": "/items/1/id", "s_progress": "/items/2/id",
    "s_done": "/items/3/id", "s_cancelled": "/items/4/id"})
http("POST", P + "/labels", body={"name": "F3 Bug", "color": "#ff0000"}, capture={"bug": "/id"})
http("POST", P + "/labels", body={"name": "F3 UI", "color": "#00ff00"}, capture={"ui": "/id"})
http("POST", P + "/milestones", body={"name": "F3 M1"}, capture={"m1": "/id"})
for name, starts, ends in [("c_prev", "2025-01-01", "2025-02-01"), ("c_cur", "2025-02-01", "2099-01-01"),
                           ("c_next", "2099-01-01", "2099-02-01")]:
    http("POST", P + "/cycles", body={"name": "F3 " + name, "starts_at": starts + "T00:00:00.000Z",
                                      "ends_at": ends + "T00:00:00.000Z"}, capture={name: "/id"})


def option(name):
    return {"name": name, "color": "#112233"}


http("POST", WS + "/task-fields", body={"name": "F3 Customer", "kind": "select",
                                        "options": [option("Acme"), option("Beta"), option("Cobalt")]},
     capture={"f_customer": "/id", "o_acme": "/options/0/id", "o_beta": "/options/1/id", "o_cobalt": "/options/2/id"})
http("POST", WS + "/task-fields", body={"name": "F3 Tags", "kind": "multi_select",
                                        "options": [option("x"), option("y")]},
     capture={"f_tags": "/id", "o_x": "/options/0/id", "o_y": "/options/1/id"})
for key, name, kind in [("f_budget", "F3 Budget", "number"), ("f_deadline", "F3 Deadline", "date"),
                        ("f_notes", "F3 Notes", "text"), ("f_link", "F3 Link", "url"),
                        ("f_signed", "F3 Signed", "checkbox")]:
    http("POST", WS + "/task-fields", body={"name": name, "kind": kind}, capture={key: "/id"})
fields = ["${f_customer}", "${f_tags}", "${f_budget}", "${f_deadline}", "${f_notes}", "${f_link}", "${f_signed}"]
http("PUT", P + "/fields", body={"field_ids": fields})


def task(key, header=OWNER, capture=None, **body):
    body = {"project_id": "${project}", "status_id": "${s_backlog}", **body}
    http("POST", WS + "/tasks", header=header, body=body, capture={key: "/id", **(capture or {})})


task("t_member", header=MEMBER, title="F3 Member task", capture={"member_id": "/creator_id"})
task("t1", title="F3 Alpha", priority="urgent", label_ids=["${bug}"], due_at="2030-01-15T10:00:00.000Z",
     milestone_id="${m1}", cycle_id="${c_cur}", estimate=3, capture={"owner_id": "/creator_id"})
http("PATCH", WS + "/tasks/${t1}", body={"expected_version": 0, "assignee_ids": ["${owner_id}"]})
task("t2", title="F3 Bravo", status_id="${s_progress}", priority="high", assignee_ids=["${member_id}"],
     label_ids=["${bug}", "${ui}"], due_at="2030-01-16T02:00:00.000Z", cycle_id="${c_prev}", parent_task_id="${t1}")
task("t3", title="F3 Charlie", status_id="${s_done}")
task("t4", title="F3 Delta", status_id="${s_todo}", priority="low", description="Ship 100% of the done_ish work",
     assignee_ids=["${member_id}"], label_ids=["${ui}"], due_at="2030-01-20T01:00:00.000Z", cycle_id="${c_next}",
     parent_task_id="${t1}")
task("t5", title="F3 Echo", status_id="${s_cancelled}", priority="medium",
     assignee_ids=["${owner_id}", "${member_id}"], due_at="2030-01-19T23:59:59.999Z", estimate=0)
for t, f, v in [
    ("t1", "f_customer", "${o_acme}"), ("t1", "f_budget", 10), ("t1", "f_deadline", "2026-01-10"),
    ("t1", "f_notes", "Hello World"), ("t1", "f_link", "https://example.com/a"), ("t1", "f_signed", True),
    ("t1", "f_tags", ["${o_x}", "${o_y}"]),
    ("t2", "f_customer", "${o_beta}"), ("t2", "f_budget", 2.5), ("t2", "f_deadline", "2026-02-01"),
    ("t2", "f_notes", "other"), ("t2", "f_tags", ["${o_y}"]),
    ("t3", "f_customer", "${o_cobalt}"), ("t3", "f_budget", 100), ("t3", "f_deadline", "2026-01-31"),
    ("t5", "f_customer", "${o_acme}"), ("t5", "f_budget", -1),
]:
    http("PUT", WS + "/tasks/${%s}/fields/${%s}" % (t, f), body={"value": v})

# ---- POST /tasks/query: every field and operator ---------------------------------------------------
UNKNOWN = "0190f5b4-7c1e-7a3b-8c4d-5e6f7a8b9c0d"
only("status", "is", ["started:in progress"])
only("status", "is", ["started:  IN Progress "])
only("status", "is_not", ["unstarted:backlog", "unstarted:todo"])
only("status", "is", ["${s_done}", "unstarted:todo"])
only("status", "is_not", ["${s_done}"])
only("status", "is", [UNKNOWN])
only("status_category", "is", ["completed", "cancelled"])
only("status_category", "is_not", ["completed", "cancelled", "duplicate"])
only("assignee", "is", ["me"])
only("assignee", "is", ["${member_id}", "${member_id}"])
only("assignee", "is_not", ["me"])
only("assignee", "is_empty")
only("assignee", "is_not_empty")
only("creator", "is", ["me"])
only("creator", "is_not", ["${member_id}"])
only("label", "includes_any", ["${bug}"])
only("label", "includes_all", ["${bug}", "${ui}"])
only("label", "includes_all", ["${bug}", UNKNOWN])
only("label", "excludes", ["${bug}"])
only("label", "includes_any", ["  f3 ui ", "nothing"])
only("label", "is_empty")
only("label", "is_not_empty")
only("priority", "is", ["urgent", "high"])
only("priority", "is_not", ["none"])
only("project", "is", ["${project}"])
only("project", "is_not", ["${project}"])
only("milestone", "is", ["${m1}"])
only("milestone", "is_not", ["${m1}"])
only("milestone", "is_empty")
only("milestone", "is_not_empty")
only("cycle", "is", ["${c_prev}"])
only("cycle", "is", ["current"])
only("cycle", "is", ["next", "previous"])
only("cycle", "is_not", ["current"])
only("cycle", "is_empty")
only("cycle", "is_not_empty")
only("estimate", "is_empty")
only("estimate", "is_not_empty")
only("due_date", "before", {"absolute": "2030-01-16"})
only("due_date", "after", {"absolute": "2030-01-16"})
only("due_date", "between", [{"absolute": "2030-01-16"}, {"absolute": "2030-01-19"}])
only("due_date", "before", {"instant": 1894759200000})
only("due_date", "after", {"instant": 1894759200000})
only("due_date", "between", [{"absolute": "2030-01-15"}, {"instant": 1895097599999}])
only("due_date", "before", {"relative": "today"})
only("due_date", "after", {"relative": "end_of_week", "offset_days": 3650})
only("due_date", "is_empty")
only("due_date", "is_not_empty")
only("created_at", "after", {"relative": "today", "offset_days": -1})
only("created_at", "before", {"relative": "start_of_week", "offset_days": -3650})
only("updated_at", "after", {"relative": "today", "offset_days": -1})
only("text", "contains", "alpha")
only("text", "contains", "100%")
only("text", "contains", "_ish")
only("text", "contains", "GEN-1")
only("text", "contains", " #2 ")
only("text", "contains", "3")
only("text", "contains", "Ωmega ΣΑΣ")
only("parent", "is", ["${t1}"])
only("parent", "is", ["none"])
only("parent", "is", ["none", "${t1}"])
only("parent", "is_not", ["${t1}"])
only("parent", "is_not", ["none"])
only("sub_issues", "is", ["has"])
only("sub_issues", "is", ["none"])
only("sub_issues", "is", ["has", "none"])
# custom fields
C = lambda op, field, value=None: query(group(cond("custom_field", op, value, field_id="${%s}" % field)))
C("is", "f_customer", ["${o_acme}"])
C("is", "f_customer", ["${o_acme}", "${o_beta}"])
C("is_not", "f_customer", ["${o_acme}"])
C("is_empty", "f_customer")
C("is_not_empty", "f_customer")
C("less_than", "f_budget", 10)
C("greater_than", "f_budget", 5)
C("is", "f_budget", 10.0)
C("is", "f_budget", 2.5)
C("between", "f_budget", [0, 10])
C("is_empty", "f_budget")
C("before", "f_deadline", {"absolute": "2026-01-31"})
C("after", "f_deadline", {"absolute": "2026-01-10"})
C("between", "f_deadline", [{"absolute": "2026-01-10"}, {"absolute": "2026-01-31"}])
C("before", "f_deadline", {"instant": 1769817600000})
C("is_empty", "f_deadline")
C("contains", "f_notes", "WORLD")
C("contains", "f_notes", "o")
C("is_not_empty", "f_notes")
C("contains", "f_link", "example.com/")
C("is", "f_signed", True)
C("is", "f_signed", False)
C("includes_any", "f_tags", ["${o_x}"])
C("includes_all", "f_tags", ["${o_x}", "${o_y}"])
C("excludes", "f_tags", ["${o_x}"])
C("is_empty", "f_tags")
query(group(cond("custom_field", "is_empty", field_id=UNKNOWN)))
query(group(cond("custom_field", "is", ["${o_acme}"], field_id=UNKNOWN)))
query(group(cond("custom_field", "is", False, field_id=UNKNOWN)))
# groups
query(group(cond("priority", "is", ["urgent"]), cond("label", "includes_any", ["${ui}"]), op="or"))
query(group(cond("status_category", "is_not", ["completed", "cancelled", "duplicate"]),
            group(cond("assignee", "is_empty"), group(cond("priority", "is", ["low"])), op="or")))
query(group())
query(group(group(op="or"), cond("priority", "is", ["urgent"])))
query(group(group(), cond("priority", "is", ["urgent"]), op="or"))
# show_completed, sub_issues display, parent_task_id
for show in ["past_week", "past_month", "none"]:
    query(group(), show=show)
for display in ["nested", "flat", "hidden"]:
    query(group(), sub_issues=display)
query(group(), parent_task_id="${t1}")
query(group(), parent_task_id=UNKNOWN)
# the caller resolves `me`; other roles see what they see
query(group(cond("assignee", "is", ["me"])), header=MEMBER)
query(group(cond("assignee", "is", ["me"])), header=GUEST)
query(group(), header=OUTSIDER)
query(group(), header=None)

# ---- orders and pages ----------------------------------------------------------------------------
for order_by in ["manual", "priority", "created", "updated", "title", "due_date", "estimate"]:
    for direction in ["asc", "desc"]:
        query(group(), order_by=order_by, direction=direction)
for field in ["f_budget", "f_customer", "f_deadline", "f_notes", "f_link", "f_signed", "f_tags"]:
    for direction in ["asc", "desc"]:
        query(group(), order_by="custom_field", direction=direction, order_field_id="${%s}" % field)
query(group(), order_by="custom_field", order_field_id=UNKNOWN)
# A page that ends on the seed task (the only base row) has the same cursor on both sides.
everything = group()
http("POST", WS + "/tasks/query", body={"filter": everything, "order_by": "title", "order_direction": "desc",
                                        "show_completed": "all", "limit": 1}, capture={"cur_title": "/next_cursor"})
http("POST", WS + "/tasks/query", body={"filter": everything, "order_by": "title", "order_direction": "desc",
                                        "show_completed": "all", "cursor": "${cur_title}"})
# the cursor of another query does not fit
http("POST", WS + "/tasks/query", body={"filter": everything, "order_by": "title", "order_direction": "asc",
                                        "show_completed": "all", "cursor": "${cur_title}"})
http("POST", WS + "/tasks/query", body={"filter": group(cond("priority", "is", ["none"])), "order_by": "title",
                                        "order_direction": "desc", "show_completed": "all", "cursor": "${cur_title}"})
# budget asc: four values, then empty values by id (the seed task is the first empty one)
budget = {"filter": everything, "order_by": "custom_field", "order_field_id": "${f_budget}",
          "order_direction": "asc", "show_completed": "all"}
http("POST", WS + "/tasks/query", body={**budget, "limit": 5}, capture={"cur_budget": "/next_cursor"})
http("POST", WS + "/tasks/query", body={**budget, "cursor": "${cur_budget}"})
http("POST", WS + "/tasks/query", body={**budget, "order_field_id": "${f_notes}", "cursor": "${cur_budget}"})
http("POST", WS + "/tasks/query", body={**budget, "cursor": "not-a-cursor"})
for limit in [0, 1, 100, 101]:
    query(group(), limit=limit)

# ---- invalid requests ----------------------------------------------------------------------------
ok = cond("priority", "is", ["high"])
deep = group(group(group(group(group()))))
for bad in [
    group(ok, ok, cond("priority", "is", ["critical"])),
    group(cond("priority", "contains", "x")),
    group(cond("story_points", "is", ["1"])),
    {"op": "and", "children": [], "mode": "all", "alpha": 1},
    {"op": "xor", "children": []},
    {"op": "and"},
    ["not", "a", "group"],
    None,
    deep,
    group(*[ok] * 51),
    group(cond("text", "contains", "x" * 201)),
    group(cond("text", "contains", "é" * 200)),
    group(cond("text", "contains", "")),
    group(cond("label", "includes_any", [])),
    group(cond("assignee", "is_empty", ["me"])),
    group(cond("due_date", "before", {"absolute": "2026-02-29"})),
    group(cond("due_date", "before", {"relative": "today", "offset_days": 6.0})),
    group(cond("due_date", "before", {"relative": "today", "offset_days": 3651})),
    group(cond("due_date", "before", {"relative": "today", "at": "noon"})),
    group(cond("due_date", "before", {"absolute": "2026-09-01", "relative": "today"})),
    group(cond("due_date", "before", {"instant": 1.5})),
    group(cond("due_date", "between", [{"relative": "today"}])),
    group(cond("created_at", "is_empty")),
    group(cond("parent", "is", ["me"])),
    group(cond("sub_issues", "is_not", ["has"])),
    group(cond("sub_issues", "is", ["some"])),
    group(cond("estimate", "less_than", 3)),
    group(cond("custom_field", "is_empty")),
    group(cond("estimate", "is_empty", field_id="${f_budget}")),
    group(cond("custom_field", "is", "x", field_id="${f_budget}")),
    group(cond("custom_field", "contains", "1", field_id="${f_budget}")),
    group(cond("custom_field", "includes_any", ["${o_acme}"], field_id="${f_customer}")),
    group(cond("custom_field", "before", 3, field_id="${f_deadline}")),
    group(cond("custom_field", "is", ["${o_acme}"], field_id="${f_signed}")),
    group({"field": "text", "operator": "contains", "value": "x", "negate": True}),
]:
    query(bad)
http("POST", WS + "/tasks/query", body={"filter": everything, "order_by": "title", "order_direction": "asc"})
query(everything, sub_issues="tree")
query(everything, order_by="custom_field")
query(everything, order_by="custom_field", order_field_id="nope")
query(everything, parent_task_id="nope")
query(everything, extra=1)

# ---- GET /tasks: the legacy parameters -----------------------------------------------------------
T = WS + "/tasks"
for params in [
    "", "?project_id=${project}", "?status_id=${s_done}", "?assignee_id=${member_id}", "?unassigned=true",
    "?label_id=${bug}", "?priority=urgent", "?search=alpha", "?search=", "?search=GEN-2", "?parent_task_id=${t1}",
    "?view=mine", "?view=mine&assignee_id=${member_id}", "?view=my_week", "?view=overdue", "?view=due_soon",
    "?view=current_week", "?view=", "?sort=priority&order=desc", "?sort=title", "?sort=created_at&order=desc",
    "?sort=updated_at", "?sort=due_date&order=desc", "?sort=estimate", "?sort=position",
    "?priority=high&assignee_id=${member_id}&label_id=${ui}", "?sort=title&order=desc&limit=1",
    # errors
    "?view=someday", "?sort=rank", "?order=up", "?priority=critical", "?project_id=nope", "?status_id=nope",
    "?search=" + "x" * 201, "?limit=abc", "?unknown=1", "?unassigned=yes", "?cursor=nope",
]:
    http("GET", T + params)
http("GET", T + "?sort=title&order=desc&limit=1", capture={"cur_get": "/next_cursor"})
http("GET", T + "?sort=title&order=desc&cursor=${cur_get}")
http("GET", T + "?sort=title&order=asc&cursor=${cur_get}")
http("GET", T + "?view=mine", header=MEMBER)
http("GET", T + "?view=mine", header=GUEST)
http("GET", T, header=OUTSIDER)
http("GET", T, header=None)
http("GET", "/api/v1/workspaces/nope/tasks")

json.dump({"version": 1, "name": "d3-filter", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
          sys.stdout, indent=1, ensure_ascii=False)
sys.stdout.write("\n")
