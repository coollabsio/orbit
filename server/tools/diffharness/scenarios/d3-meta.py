#!/usr/bin/env python3
"""Writes the D3-META scenarios: d3-projects.json (projects, members, trash), d3-statuses-labels.json,
d3-cycles-milestones.json and d3-fields.json, into the folder of this script.

Base: d3-prep.sh (sqlite or pg). Each scenario makes its own projects (keys D3P*, D3S*, D3C*, D3F*), so the four
run on the same base in any order. Users: owner, member, admin, guest, outsider (tokens from d3-prep.sh); the
admin, guest and outsider ids are fixed by d3-prep.sh, the member's id comes from a private project it creates.
Steps that need a task use POST /tasks (CORE).

    python3 d3-meta.py
"""
import json
import os

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
ADMIN_ID = "01a23dc1-0000-7000-8000-00000000d3a1"
GUEST_ID = "01a23dc1-0000-7000-8000-00000000d3a2"
OUTSIDER_ID = "01a23dc1-0000-7000-8000-00000000d3a3"
WS = "/api/v1/workspaces/${ws}"
MISSING = "01a23dc1-0000-7000-8000-0000000000ff"  # a v7 id that names nothing
steps = []


def http(method, path, header=OWNER, body=None, capture=None, raw=None):
    step = {"kind": "http", "method": method, "path": path}
    if header is not None:
        step["header"] = header
    if body is not None:
        step["json"] = body
    if raw is not None:
        step["text"] = raw
        step.setdefault("header", {})
        step["header"] = {**step["header"], "content-type": "application/json"}
    if capture:
        step["capture"] = capture
    steps.append(step)


def roles(method, path, body=None, who=(MEMBER, ADMIN, GUEST, OUTSIDER, None)):
    """The same request as each role, and without a session."""
    for header in who:
        http(method, path, header=header, body=body)


def write(name):
    global steps
    here = os.path.dirname(os.path.abspath(__file__))
    with open(os.path.join(here, name + ".json"), "w") as out:
        json.dump({"version": 1, "name": name, "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
                  out, indent=1, ensure_ascii=False)
        out.write("\n")
    steps = []


def project(var, key, header=OWNER, private=False):
    http("POST", WS + "/projects", header=header,
         body={"name": "Meta " + key, "key": key, "color": "#123ABC", "private": private},
         capture={var: "/id"})


def task(var, project_var, title, header=OWNER, **body):
    http("POST", WS + "/tasks", header=header, body={"project_id": "${" + project_var + "}", "title": title, **body},
         capture={var: "/id"})


# ---- d3-projects ---------------------------------------------------------------------------------------------
P = WS + "/projects"
roles("GET", P)
http("GET", P + "?limit=1")
# The seed has one project, so next_cursor is null: a page 2 request would send "cursor=null" text that hyper rejects before routing.
for bad in ["?cursor=nope", "?limit=abc", "?limit=-1", "?unknown=1", "?limit=0", "?limit=1000"]:
    http("GET", P + bad)
http("GET", "/api/v1/workspaces/nope/projects")
http("GET", "/api/v1/workspaces/" + MISSING + "/projects")

project("p1", " d3p_1 ")
project("pm", "D3PM", header=MEMBER, private=True)
http("GET", P + "/${pm}/members", header=MEMBER, capture={"member_id": "/0/user_id"})
project("pa", "D3PA", header=ADMIN)
roles("POST", P, body={"name": "Nope", "key": "D3PX", "color": "#000000"}, who=(GUEST, OUTSIDER, None))
for body in [
    {"name": " ", "key": "D3PX", "color": "#000000"},
    {"name": "x" * 201, "key": "D3PX", "color": "#000000"},
    {"name": "Bad", "key": "a-b", "color": "#000000"},
    {"name": "Bad", "key": "K" * 21, "color": "#000000"},
    {"name": "Bad", "key": "", "color": "#000000"},
    {"name": "Bad", "key": "D3PX", "color": "red"},
    {"name": "Bad", "key": "D3PX", "color": "#12345g"},
    {"name": "Dup", "key": "d3p_1", "color": "#000000"},
    {"name": "Bad", "key": "D3PX"},
    {"name": "Bad", "key": "D3PX", "color": "#000000", "extra": 1},
    {"name": "Bad", "key": "D3PX", "color": "#000000", "private": None},
    {"name": 5, "key": "D3PX", "color": "#000000"},
]:
    http("POST", P, body=body)
http("POST", P, raw="not json")
http("POST", P, raw='{"name":"A","key":"B","color":"#000000"} trailing')
http("POST", P, header=None, raw="not json")

U = P + "/${p1}"
update = {"name": "Meta renamed", "key": "D3P_1", "color": "#abcdef", "expected_version": 0}
http("PATCH", U, body={**update, "expected_version": 9})
roles("PATCH", U, body=update)
http("PATCH", P + "/nope", body=update)
http("PATCH", P + "/" + MISSING, body=update)
http("PATCH", U, body={**update, "name": ""})
http("PATCH", U, body={**update, "key": "D3PM"})
http("PATCH", U, body={"name": "x", "key": "y", "color": "#000000"})
http("PATCH", U, body={**update, "auto_close_parent": False, "auto_close_sub_issues": None})
http("PATCH", U, body={**update, "expected_version": 1, "private": True, "auto_close_sub_issues": False})
http("GET", U + "/members")
http("PATCH", U, body={**update, "expected_version": 2, "private": False})
http("PATCH", P + "/${pm}", header=MEMBER, body={"name": "Meta pm", "key": "D3PM", "color": "#000000", "expected_version": 0})

# members
M = P + "/${pm}/members"
roles("GET", M)
http("GET", M)
http("GET", P + "/nope/members")
http("GET", P + "/" + MISSING + "/members")
http("POST", M, header=MEMBER, body={"user_id": ADMIN_ID})
http("POST", M, header=MEMBER, body={"user_id": ADMIN_ID})
http("GET", M, header=ADMIN)
for user in [GUEST_ID, OUTSIDER_ID, "nope", MISSING]:
    http("POST", M, header=MEMBER, body={"user_id": user})
http("POST", M, header=MEMBER, body={})
http("POST", M, header=MEMBER, body={"user_id": 5})
roles("POST", M, body={"user_id": "${member_id}"}, who=(GUEST, OUTSIDER, None))
http("POST", U + "/members", header=MEMBER, body={"user_id": "${member_id}"})
http("POST", U + "/members", body={"user_id": "${member_id}"})
http("GET", U + "/members", header=MEMBER)
http("DELETE", M + "/" + ADMIN_ID, header=MEMBER)
http("DELETE", M + "/" + ADMIN_ID, header=MEMBER)
http("GET", M, header=ADMIN)
http("DELETE", M + "/nope", header=MEMBER)
http("DELETE", U + "/members/${member_id}", header=MEMBER)
http("DELETE", U + "/members/${member_id}", header=GUEST)
http("DELETE", U + "/members/${member_id}")
http("DELETE", U + "/members/${member_id}", header=None)
http("GET", P, header=MEMBER)
http("GET", P, header=ADMIN)

# trash, restore, purge
project("t1", "D3PT")
task("t1_task", "t1", "Meta trashed task")
http("DELETE", P + "/${t1}")
http("DELETE", P + "/${t1}?expected_version=x")
http("DELETE", P + "/${t1}?expected_version=4")
roles("DELETE", P + "/${t1}?expected_version=0", who=(MEMBER, GUEST, OUTSIDER, None))
http("DELETE", P + "/nope?expected_version=0")
http("DELETE", P + "/${t1}?expected_version=0")
http("DELETE", P + "/${t1}?expected_version=1")
roles("GET", P + "/trash")
http("GET", P + "/trash?limit=1&cursor=nope")
http("GET", P + "/trash/${t1}")
roles("GET", P + "/trash/${t1}")
http("GET", P + "/trash/${p1}")
http("GET", P + "/trash/nope")
http("GET", P + "/trash/${t1}/tasks")
http("GET", P + "/trash/${t1}/tasks?limit=1")
roles("GET", P + "/trash/${t1}/tasks")
http("GET", P + "/trash/${p1}/tasks")
http("GET", P + "/trash/${t1}/tasks?cursor=nope")
http("GET", U + "/statuses")
http("GET", P + "/${t1}/statuses")
project("t2", "D3PT")
http("POST", P + "/${t1}/restore", body={"expected_version": 1})
http("DELETE", P + "/${t2}?expected_version=0")
http("POST", P + "/${t1}/restore", body={"expected_version": 0})
http("POST", P + "/${t1}/restore", body={})
roles("POST", P + "/${t1}/restore", body={"expected_version": 1}, who=(MEMBER, GUEST, OUTSIDER, None))
http("POST", P + "/nope/restore", body={"expected_version": 1})
http("POST", P + "/${t1}/restore", body={"expected_version": 1})
http("POST", P + "/${t1}/restore", body={"expected_version": 2})
http("DELETE", P + "/${t1}/permanent")
http("DELETE", P + "/${t1}?expected_version=2")
roles("DELETE", P + "/${t1}/permanent", who=(MEMBER, GUEST, OUTSIDER, None))
http("DELETE", P + "/nope/permanent")
http("DELETE", P + "/" + MISSING + "/permanent")
http("DELETE", P + "/${t2}/permanent", header=ADMIN)
http("DELETE", P + "/${t1}/permanent")
http("DELETE", P + "/${t1}/permanent")
http("GET", P + "/trash/${t1}")
http("GET", P + "/trash")
# a member who manages a private project trashes and restores it
http("DELETE", P + "/${pm}?expected_version=1", header=MEMBER)
http("GET", P + "/trash", header=MEMBER)
http("GET", P + "/trash", header=ADMIN)
http("GET", P + "/trash/${pm}", header=MEMBER)
http("POST", P + "/${pm}/restore", header=MEMBER, body={"expected_version": 2})
write("d3-projects")

# ---- d3-statuses-labels --------------------------------------------------------------------------------------
project("ps", "D3S")
project("ps_private", "D3SP", private=True)
S = WS + "/projects/${ps}/statuses"
http("GET", S, capture={"s_backlog": "/items/0/id", "s_todo": "/items/1/id", "s_progress": "/items/2/id",
                        "s_done": "/items/3/id", "s_dup": "/items/5/id"})
roles("GET", S)
# Pages of the seed project: a cursor holds the project and status ids, which differ between the sides for new ones.
http("GET", WS + "/projects?limit=1", capture={"seed": "/items/0/id"})
http("GET", WS + "/projects/${seed}/statuses?limit=2", capture={"cur": "/next_cursor"})
http("GET", WS + "/projects/${seed}/statuses?limit=2&cursor=${cur}")
http("GET", WS + "/projects/${ps_private}/statuses?cursor=${cur}")
for bad in ["?cursor=nope", "?limit=x", "?other=1"]:
    http("GET", S + bad)
http("GET", WS + "/projects/nope/statuses")
http("GET", WS + "/projects/${ps_private}/statuses", header=MEMBER)
http("GET", WS + "/projects/${ps_private}/statuses", header=ADMIN)

http("POST", S, body={"name": " Review ", "description": "Look again", "color": "#ABCDEF", "category": "started"},
     capture={"s_review": "/id"})
http("POST", S, body={"name": "Shipped", "color": "#000000", "category": "completed", "position": -5},
     capture={"s_shipped": "/id"})
roles("POST", S, body={"name": "No", "color": "#000000", "category": "started"})
for body in [
    {"name": "Dup", "color": "#000000", "category": "duplicate"},
    {"name": "Bad", "color": "#000000", "category": "done"},
    {"name": "Bad", "color": "000000", "category": "started"},
    {"name": "  ", "color": "#000000", "category": "started"},
    {"name": "x" * 201, "color": "#000000", "category": "started"},
    {"name": "Bad", "description": "d" * 20001, "color": "#000000", "category": "started"},
    {"name": "Bad", "color": "#000000"},
    {"name": "Bad", "description": None, "color": "#000000", "category": "started"},
    {"name": "Bad", "color": "#000000", "category": "started", "position": "1"},
]:
    http("POST", S, body=body)
http("POST", WS + "/projects/nope/statuses", body={"name": "x", "color": "#000000", "category": "started"})

upd = {"name": "Review 2", "color": "#000000", "category": "started", "position": 7, "expected_version": 0}
http("PATCH", S + "/${s_review}", body={**upd, "expected_version": 3})
roles("PATCH", S + "/${s_review}", body=upd)
http("PATCH", S + "/${s_review}", body={**upd, "description": None})
http("PATCH", S + "/${s_review}", body=upd)
http("PATCH", S + "/${s_review}", body={**upd, "description": "", "expected_version": 1})
http("PATCH", S + "/${s_review}", body={**upd, "category": "duplicate", "expected_version": 2})
http("PATCH", S + "/${s_dup}", body={"name": "Dup", "color": "#000000", "category": "cancelled", "position": 5, "expected_version": 0})
http("PATCH", S + "/${s_dup}", body={"name": "Duplicate!", "color": "#111111", "category": "duplicate", "position": 9, "expected_version": 0})
http("PATCH", S + "/" + MISSING, body=upd)
http("PATCH", S + "/nope", body=upd)
http("PATCH", S + "/${s_review}", body={**upd, "description": "d" * 20001, "expected_version": 2})
http("PATCH", S + "/${s_review}", body={"name": "x"})

task("st_task", "ps", "Meta status task", status_id="${s_progress}")
http("PATCH", S + "/${s_progress}", body={"name": "Doing", "color": "#000000", "category": "completed", "position": 2, "expected_version": 0})
http("GET", WS + "/tasks/${st_task}")

R = S + "/reorder"
item = lambda id_, version, position: {"id": id_, "expected_version": version, "position": position}
http("POST", R, body={"items": [item("${s_backlog}", 0, 10), item("${s_todo}", 0, 11)]})
roles("POST", R, body={"items": [item("${s_backlog}", 1, 12)]})
for body in [{"items": []}, {"items": [item("${s_todo}", 1, 1), item("${s_todo}", 1, 2)]},
             {"items": [item("${s_todo}", 0, 1)]}, {"items": [item(MISSING, 0, 1)]}, {"items": [item("nope", 0, 1)]},
             {"items": [{"id": "${s_todo}", "position": 1}]}, {"items": [item("${s_todo}", 1, 1)] * 101}, {}]:
    http("POST", R, body=body)
http("GET", S)

D = S + "/${s_review}"
http("DELETE", S + "/${s_dup}?expected_version=1")
http("DELETE", S + "/${s_progress}?expected_version=1")
http("DELETE", D)
http("DELETE", D + "?expected_version=0")
roles("DELETE", D + "?expected_version=2")
http("DELETE", D + "?expected_version=2")
http("DELETE", D + "?expected_version=2")
http("GET", S)

# labels
L = WS + "/projects/${ps}/labels"
http("POST", L, body={"name": " Bug ", "color": "#FF0000"}, capture={"l_bug": "/id"})
http("POST", L, body={"name": "Feature", "color": "#00ff00"}, capture={"l_feature": "/id"})
http("POST", WS + "/projects/${ps_private}/labels", body={"name": "Secret", "color": "#0000ff"})
roles("POST", L, body={"name": "No", "color": "#000000"})
for body in [{"name": "Bug", "color": "#000000"}, {"name": "x" * 101, "color": "#000000"}, {"name": " ", "color": "#000000"},
             {"name": "Bad", "color": "#ff00"}, {"name": "Bad"}, {"name": "Bad", "color": "#000000", "x": 1}]:
    http("POST", L, body=body)
http("POST", WS + "/projects/nope/labels", body={"name": "x", "color": "#000000"})
roles("GET", WS + "/labels")
http("GET", WS + "/labels")
http("GET", WS + "/labels?limit=1", capture={"lcur": "/next_cursor"})
http("GET", WS + "/labels?limit=1&cursor=${lcur}")
http("GET", L + "?cursor=${lcur}")
http("GET", WS + "/labels?cursor=zz")
roles("GET", L)
http("GET", L + "?limit=1", capture={"plcur": "/next_cursor"})
http("GET", L + "?limit=1&cursor=${plcur}")
http("GET", WS + "/projects/${ps_private}/labels", header=MEMBER)
lu = {"name": "Defect", "color": "#000000", "expected_version": 0}
http("PATCH", L + "/${l_bug}", body={**lu, "expected_version": 5})
roles("PATCH", L + "/${l_bug}", body=lu)
http("PATCH", L + "/${l_bug}", body={**lu, "name": "Feature"})
http("PATCH", L + "/${l_bug}", body={**lu, "name": ""})
http("PATCH", L + "/" + MISSING, body=lu)
http("PATCH", L + "/${l_bug}", body=lu)
http("PATCH", L + "/${l_bug}", body={"name": "x", "color": "#000000"})
http("DELETE", L + "/${l_bug}?expected_version=0")
roles("DELETE", L + "/${l_bug}?expected_version=1")
http("DELETE", L + "/${l_bug}")
http("DELETE", L + "/${l_bug}?expected_version=1")
http("DELETE", L + "/${l_bug}?expected_version=1")
http("GET", L)
write("d3-statuses-labels")

# ---- d3-cycles-milestones ------------------------------------------------------------------------------------
project("pc", "D3C")
C = WS + "/projects/${pc}/cycles"
day = lambda n: "2031-01-%02dT00:00:00.000Z" % n
roles("GET", C)
http("POST", C, header=MEMBER, body={"name": "  ", "starts_at": day(1), "ends_at": day(8)}, capture={"c1": "/id"})
http("POST", C, header=MEMBER, body={"name": " Two ", "starts_at": day(8), "ends_at": day(15)}, capture={"c2": "/id"})
http("POST", C, body={"starts_at": "2031-01-20T00:00:00+02:00", "ends_at": day(25)}, capture={"c3": "/id"})
roles("POST", C, body={"starts_at": day(26), "ends_at": day(27)}, who=(GUEST, OUTSIDER, None))
roles("POST", C, body={"starts_at": day(27), "ends_at": day(26)}, who=(GUEST, OUTSIDER, None))
for body in [{"starts_at": day(7), "ends_at": day(9)}, {"starts_at": day(10), "ends_at": day(10)},
             {"name": "x" * 201, "starts_at": day(26), "ends_at": day(27)}, {"starts_at": "tomorrow", "ends_at": day(27)},
             {"ends_at": day(27)}, {"starts_at": day(26), "ends_at": day(27), "extra": True},
             {"starts_at": 1, "ends_at": day(27)}]:
    http("POST", C, body=body)
http("POST", WS + "/projects/nope/cycles", body={"starts_at": day(26), "ends_at": day(27)})
http("GET", C, header=MEMBER)
http("GET", C + "?anything=1")
http("GET", WS + "/projects/" + MISSING + "/cycles")

cu = C + "/${c2}"
http("PATCH", cu, body={"expected_version": 4, "name": "Late"})
roles("PATCH", cu, body={"expected_version": 0, "name": "By role"})
http("PATCH", cu, body={"expected_version": 0, "starts_at": day(5)})
http("PATCH", cu, body={"expected_version": 0, "ends_at": day(8)})
http("PATCH", cu, body={"expected_version": 0, "name": "x" * 201})
http("PATCH", C + "/" + MISSING, body={"expected_version": 0})
http("PATCH", cu, body={"name": "no version"})
http("PATCH", cu, body={"expected_version": 1, "name": None, "ends_at": day(16)})
http("PATCH", cu, body={"expected_version": 2, "name": "   "})

task("ct_open", "pc", "Meta open cycle task", cycle_id="${c1}", estimate=3)
task("ct_done", "pc", "Meta done cycle task", cycle_id="${c1}", estimate=5)
http("GET", WS + "/projects/${pc}/statuses", capture={"pc_done": "/items/3/id"})
http("PATCH", WS + "/tasks/${ct_done}", body={"expected_version": 0, "status_id": "${pc_done}"})
http("GET", C)
mv = C + "/${c1}/move-unfinished"
roles("POST", mv)
http("POST", mv)
http("POST", mv)
http("GET", C)
http("POST", C + "/${c3}/move-unfinished")
http("POST", C + "/" + MISSING + "/move-unfinished")
http("POST", C + "/nope/move-unfinished")
http("DELETE", C + "/${c1}")
http("DELETE", C + "/${c1}?expected_version=9")
roles("DELETE", C + "/${c3}?expected_version=0", who=(GUEST, OUTSIDER, None))
http("DELETE", C + "/${c1}?expected_version=0")
http("DELETE", C + "/${c1}?expected_version=0")
http("GET", C)
http("POST", C, body={"starts_at": day(28), "ends_at": day(29)})

# milestones
MS = WS + "/projects/${pc}/milestones"
roles("GET", MS)
http("POST", MS, header=MEMBER, body={"name": "Alpha", "description": "First", "target_at": "2031-02-01T00:00:00Z"},
     capture={"m1": "/id"})
http("POST", MS, header=MEMBER, body={"name": " Beta ", "description": "   "}, capture={"m2": "/id"})
http("POST", MS, body={"name": "Gamma", "description": None, "target_at": None}, capture={"m3": "/id"})
roles("POST", MS, body={"name": "Nope"}, who=(GUEST, OUTSIDER, None))
for body in [{"name": "Alpha"}, {"name": "alpha"}, {"name": ""}, {"name": "x" * 201}, {"name": "D", "description": "d" * 20001},
             {"name": "D", "target_at": "soon"}, {}, {"name": "D", "position": 1}]:
    http("POST", MS, body=body)
http("GET", MS)
task("mt", "pc", "Meta milestone task", milestone_id="${m1}", estimate=2)
http("GET", MS)
mr = MS + "/reorder"
http("POST", mr, body={"items": [item("${m1}", 0, 5), item("${m3}", 0, -1)]})
roles("POST", mr, body={"items": [item("${m2}", 0, 9)]})
for body in [{"items": []}, {"items": [item("${m2}", 0, 1), item("${m2}", 0, 2)]}, {"items": [item("${m2}", 7, 1)]},
             {"items": [item(MISSING, 0, 1)]}, {"items": [item("nope", 0, 1)]}, {"items": [{"id": "${m2}"}]}]:
    http("POST", mr, body=body)
mu = MS + "/${m1}"
http("PATCH", mu, body={"expected_version": 0, "name": "Late"})
roles("PATCH", mu, body={"expected_version": 1, "position": 2})
http("PATCH", mu, body={"expected_version": 1, "name": "Gamma"})
http("PATCH", mu, body={"expected_version": 1, "name": " "})
http("PATCH", mu, body={"expected_version": 1, "description": "d" * 20001})
http("PATCH", mu, body={"expected_version": 1, "target_at": "never"})
http("PATCH", mu, body={"expected_version": 1, "description": None, "target_at": None, "name": "Alpha 2"})
http("PATCH", mu, body={"expected_version": 2, "description": "  ", "position": 0, "target_at": "2031-03-01T12:00:00.000Z"})
http("PATCH", MS + "/" + MISSING, body={"expected_version": 0})
http("PATCH", mu, body={"name": "x"})
http("DELETE", mu + "?expected_version=0")
roles("DELETE", MS + "/${m2}?expected_version=0", who=(GUEST, OUTSIDER, None))
http("DELETE", mu + "?expected_version=3")
http("DELETE", mu + "?expected_version=3")
http("GET", MS)
http("GET", WS + "/tasks/${mt}")
write("d3-cycles-milestones")

# ---- d3-fields -----------------------------------------------------------------------------------------------
F = WS + "/task-fields"
roles("GET", F)
http("GET", F, capture={"f_time": "/items/0/id"})
project("pf", "D3F")
project("pf2", "D3F2", header=MEMBER)
opts = [{"name": " UI ", "color": "#FF0000"}, {"name": "API", "color": "#00ff00"}, {"name": "Docs", "color": "#0000ff"}]
http("POST", F, header=MEMBER, body={"name": " Area ", "kind": "select", "options": opts},
     capture={"f_area": "/id", "o_ui": "/options/0/id", "o_api": "/options/1/id", "o_docs": "/options/2/id"})
http("POST", F, body={"name": "Tags", "kind": "multi_select", "options": opts},
     capture={"f_tags": "/id", "t_ui": "/options/0/id", "t_api": "/options/1/id"})
for name, kind, var in [("Notes", "text", "f_text"), ("Points", "number", "f_num"), ("Due day", "date", "f_date"),
                        ("Done?", "checkbox", "f_check"), ("Link", "url", "f_url")]:
    http("POST", F, body={"name": name, "kind": kind}, capture={var: "/id"})
http("POST", F, body={"name": "Clock", "kind": "time_tracking"})
roles("POST", F, body={"name": "Role field", "kind": "text"}, who=(GUEST, OUTSIDER, None))
for body in [
    {"name": "area", "kind": "text"},
    {"name": "  ", "kind": "text"},
    {"name": "x" * 101, "kind": "text"},
    {"name": "Weird", "kind": "weird"},
    {"name": "Weird", "kind": None},
    {"name": "Weird"},
    {"name": "Opts", "kind": "text", "options": [{"name": "A", "color": "#000000"}]},
    {"name": "Opts", "kind": "select", "options": [{"name": "A"}]},
    {"name": "Opts", "kind": "select", "options": [{"name": "A", "color": "#000000", "extra": 1}]},
    {"name": "Opts", "kind": "select", "options": [{"name": "A", "color": "#000000"}, {"name": "a", "color": "#000000"}]},
    {"name": "Opts", "kind": "select", "options": [{"name": " ", "color": "#000000"}]},
    {"name": "Opts", "kind": "select", "options": [{"name": "A", "color": "black"}]},
    {"name": "Opts", "kind": "select", "options": [{"name": "o%d" % i, "color": "#000000"} for i in range(101)]},
    {"name": "Opts", "kind": "select", "options": None},
    {"name": "Opts", "kind": "select", "options": [{"id": None, "name": "A", "color": "#000000"}]},
]:
    http("POST", F, body=body)
http("GET", F)
http("GET", F, header=MEMBER)

fa = F + "/${f_area}"
http("PATCH", fa, header=MEMBER, body={"expected_version": 3, "name": "Late"})
http("PATCH", F + "/${f_text}", header=MEMBER, body={"expected_version": 0, "name": "Mine?"})
http("PATCH", F + "/${f_text}", header=ADMIN, body={"expected_version": 0, "name": "Notes 2"})
roles("PATCH", fa, body={"expected_version": 0, "name": "Role"}, who=(GUEST, OUTSIDER, None))
http("PATCH", fa, header=MEMBER, body={"expected_version": 0, "name": "Tags"})
http("PATCH", fa, header=MEMBER, body={"expected_version": 0, "name": " "})
http("PATCH", fa, header=MEMBER, body={"expected_version": 0, "options": [{"name": "A"}]})
http("PATCH", F + "/" + MISSING, body={"expected_version": 0})
http("PATCH", F + "/nope", body={"expected_version": 0})
http("PATCH", fa, header=MEMBER, body={"name": "x"})
http("PATCH", F + "/${f_num}", body={"expected_version": 0, "options": [{"name": "A", "color": "#000000"}]})
http("PATCH", F + "/${f_num}", body={"expected_version": 0, "options": []})

PF = WS + "/projects/${pf}/fields"
roles("GET", PF)
http("GET", PF)
roles("PUT", PF, body={"field_ids": ["${f_area}"]})
for body in [{"field_ids": ["${f_area}", "${f_area}"]}, {"field_ids": ["nope"]}, {"field_ids": [MISSING]}, {},
             {"field_ids": "x"}]:
    http("PUT", PF, body=body)
http("PUT", WS + "/projects/nope/fields", body={"field_ids": []})
http("PUT", PF, body={"field_ids": ["${f_num}", "${f_area}", "${f_tags}", "${f_text}", "${f_date}", "${f_check}",
                                    "${f_url}", "${f_time}"]})
http("PUT", WS + "/projects/${pf2}/fields", header=MEMBER, body={"field_ids": ["${f_area}"]})
http("GET", F)

task("ft", "pf", "Meta field task")
task("ft2", "pf2", "Meta field task 2", header=MEMBER)
V = WS + "/tasks/${ft}/fields"
roles("GET", V)
for fid, value in [("f_num", 12.5), ("f_num", "12"), ("f_num", 1e16), ("f_num", 1000000000000000), ("f_num", -0.0),
                   ("f_text", "  hello  "), ("f_text", "x" * 2001), ("f_text", 5), ("f_date", "2026-02-28"),
                   ("f_date", "2026-02-30"), ("f_date", "2026-2-3"), ("f_area", "${o_ui}"), ("f_area", "nope"),
                   ("f_tags", ["${t_api}", "${t_ui}", "${t_api}"]), ("f_tags", ["nope"]), ("f_tags", "${t_ui}"),
                   ("f_check", True), ("f_url", "https://example.com/a?b=1"), ("f_url", "javascript:alert(1)"),
                   ("f_url", "ftp://example.com"), ("f_url", "https://exa mple.com"), ("f_time", 30), ("f_time", None)]:
    http("PUT", V + "/${" + fid + "}", body={"value": value})
http("PUT", V + "/${f_num}", raw='{"value": 1e3}')
http("PUT", V + "/${f_num}", raw='{"value": 2.50}')
http("PUT", V + "/${f_num}", body={})
http("PUT", V + "/${f_num}", body={"value": 1, "x": 2})
roles("PUT", V + "/${f_check}", body={"value": False})
http("PUT", V + "/" + MISSING, body={"value": 1})
http("PUT", V + "/nope", body={"value": 1})
http("PUT", WS + "/tasks/nope/fields/${f_num}", body={"value": 1})
http("PUT", WS + "/tasks/${ft2}/fields/${f_num}", body={"value": 1})
http("PUT", WS + "/tasks/${ft2}/fields/${f_area}", header=MEMBER, body={"value": "${o_api}"})
http("GET", V)
http("GET", WS + "/tasks/nope/fields")
http("GET", WS + "/tasks/" + MISSING + "/fields")
# option removal drops values on read; an option id that the field does not have becomes a new option
http("PATCH", fa, header=MEMBER, body={"expected_version": 0, "options": [
    {"id": "${o_api}", "name": "API", "color": "#00FF00"}, {"id": "forged", "name": "Web", "color": "#000000"}]})
http("PATCH", F + "/${f_tags}", body={"expected_version": 0, "options": [{"id": "${t_api}", "name": "API", "color": "#00ff00"}]})
http("GET", V)
http("GET", WS + "/tasks/${ft}")
for fid in ["f_text", "f_check", "f_tags"]:
    http("PUT", V + "/${" + fid + "}", body={"value": None})
http("PUT", V + "/${f_text}", body={"value": "   "})
http("PUT", V + "/${f_check}", body={"value": False})
http("GET", V)
http("PUT", PF, body={"field_ids": ["${f_area}"]})
http("PUT", V + "/${f_num}", body={"value": 3})
http("GET", V)
http("DELETE", fa, header=MEMBER)
http("DELETE", fa + "?expected_version=0", header=MEMBER)
roles("DELETE", fa + "?expected_version=1", who=(GUEST, OUTSIDER, None))
http("DELETE", F + "/${f_num}?expected_version=1", header=MEMBER)
http("DELETE", fa + "?expected_version=1", header=MEMBER)
http("DELETE", fa + "?expected_version=1", header=MEMBER)
http("GET", PF)
http("GET", V)
http("GET", F)
write("d3-fields")
