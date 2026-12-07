#!/usr/bin/env python3
"""Writes d3-subissues.json and d3-relations.json: sub-issues (parents, ancestors, the close automation) and task
relations, through the task routes.

Base: d3-prep.sh (sqlite or pg). The scenarios make their own tasks in the seed project (GEN) and in projects they
create. Task versions start at 0 and are counted here, so every PATCH names the version it expects.

    python3 d3-subrel.py subissues > d3-subissues.json
    python3 d3-subrel.py relations > d3-relations.json
"""
import json
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
WS = "/api/v1/workspaces/${ws}"
TASKS = WS + "/tasks"
MISSING = "01a23dc1-0000-7000-8000-0000000beef0"  # a UUIDv7 no row has
steps = []


def http(method, path, header=OWNER, body=None, capture=None, text=None):
    step = {"kind": "http", "method": method, "path": path}
    if header is not None:
        step["header"] = dict(header)
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
        step.setdefault("header", {})["content-type"] = "application/json"
    if capture:
        step["capture"] = capture
    steps.append(step)


def statuses(project, prefix):
    """Captures a project's statuses by position: backlog, todo, progress, done, cancelled, duplicate."""
    names = ["backlog", "todo", "progress", "done", "cancelled", "duplicate"]
    http("GET", WS + "/projects/" + project + "/statuses",
         capture={prefix + name: "/items/%d/id" % i for i, name in enumerate(names)})


versions = {}


def create(name, title, status="${s_todo}", parent=None, project="${project}", header=OWNER, **extra):
    body = {"project_id": project, "status_id": status, "title": title}
    if parent is not None:
        body["parent_task_id"] = parent
    body.update(extra)
    http("POST", TASKS, header=header, body=body, capture={name: "/id"} if name else None)
    if name:
        versions[name] = 0


def patch(name, header=OWNER, bump=True, **changes):
    """PATCHes task ${name} at its counted version; bump=False for a request that fails."""
    http("PATCH", TASKS + "/${%s}" % name, header=header, body={"expected_version": versions[name], **changes})
    if bump:
        versions[name] += 1


def closed_by_automation(*names):
    for name in names:
        versions[name] += 1


def get(name, suffix="", header=OWNER):
    http("GET", TASKS + "/${%s}" % name + suffix, header=header)


def base():
    http("GET", WS + "/projects?limit=100", capture={"project": "/items/0/id"})
    statuses("${project}", "s_")


def subissues():
    base()
    http("POST", WS + "/projects", body={"name": "SR Private", "key": "SRP", "color": "#224466", "private": True},
         capture={"priv": "/id"})
    statuses("${priv}", "p_")
    http("POST", WS + "/projects", body={"name": "SR Flags", "key": "SRF", "color": "#446688"},
         capture={"flags": "/id"})
    statuses("${flags}", "f_")

    # A tree, read back through the task endpoint and the children list.
    create("root", "SR Root")
    create("child", "SR Child", parent="${root}")
    create("grand", "SR Grandchild", parent="${child}")
    create("child2", "SR Child two", parent="${child}")
    get("grand")
    get("root")
    http("GET", TASKS + "?parent_task_id=${child}")
    http("POST", TASKS + "/query", body={"filter": {"op": "and", "children": []}, "order_by": "title",
                                         "order_direction": "asc", "show_completed": "all",
                                         "parent_task_id": "${child}"})

    # Parent errors on create.
    create(None, "SR Missing parent", parent=MISSING)
    create(None, "SR Bad parent", parent="not-a-uuid")
    create(None, "SR Bad parent v4", parent="6f1c2a4e-8b1d-4f7a-9c3e-2b5d7e9f1a0c")
    create("priv_task", "SR Private parent", status="${p_todo}", project="${priv}")
    create(None, "SR Member under private", parent="${priv_task}", header=MEMBER)
    create(None, "SR Guest", parent="${root}", header=GUEST)
    create(None, "SR Outsider", parent="${root}", header=OUTSIDER)
    create(None, "SR No session", parent="${root}", header={})
    create("member_sub", "SR Member sub-issue", parent="${root}", header=MEMBER)
    http("POST", TASKS, text='{"project_id":"${project}","status_id":"${s_todo}","title":"x","parent_task_id":1}')
    http("POST", TASKS, text='{"project_id":"${project}","status_id":"${s_todo}","title":"x","parent":"${root}"}')
    http("POST", TASKS, text='{"project_id":', header=OWNER)
    http("POST", "/api/v1/workspaces/not-a-workspace/tasks",
         body={"project_id": "${project}", "status_id": "${s_todo}", "title": "x"})

    # Parent errors on PATCH: cycles, a trashed parent, a parent out of the member's scope.
    patch("root", bump=False, parent_task_id="${root}")
    patch("root", bump=False, parent_task_id="${grand}")
    patch("child", bump=False, parent_task_id="${grand}")
    create("trashed", "SR Trashed")
    http("DELETE", TASKS + "/${trashed}?expected_version=0")
    patch("grand", bump=False, parent_task_id="${trashed}")
    patch("grand", bump=False, parent_task_id=MISSING)
    patch("grand", bump=False, parent_task_id="nope")
    patch("member_sub", header=MEMBER, bump=False, parent_task_id="${priv_task}")
    patch("member_sub", header=GUEST, bump=False, parent_task_id="${child}")
    patch("member_sub", header=OUTSIDER, bump=False, parent_task_id="${child}")
    http("PATCH", TASKS + "/${member_sub}", header={}, body={"expected_version": 0, "parent_task_id": None})
    http("PATCH", TASKS + "/${member_sub}", text='{"expected_version":0,"parent_task_id":5}')
    # The member moves its sub-issue to another parent, then detaches it.
    patch("member_sub", header=MEMBER, parent_task_id="${child2}")
    get("child2")
    patch("member_sub", header=MEMBER, parent_task_id=None)

    # Rule A: the last open child closes its parent, and the chain above it.
    patch("grand", status_id="${s_done}")
    patch("child2", status_id="${s_cancelled}")
    closed_by_automation("child", "root")
    get("root")
    get("child")
    get("root", "/activity")

    # Rule B: closing a parent closes its open descendants, through closed ones, in their own projects.
    create("pb", "SR Parent B", status="${s_progress}")
    create("b1", "SR B open", parent="${pb}")
    create("b2", "SR B done", status="${s_done}", parent="${pb}")
    create("b3", "SR B deep", status="${s_backlog}", parent="${b2}")
    create("b4", "SR B other project", status="${f_todo}", project="${flags}", parent="${pb}")
    patch("pb", status_id="${s_cancelled}")
    closed_by_automation("b1", "b3", "b4")
    get("b4")
    get("pb")

    # A cancelled child that becomes completed can now complete its parent.
    create("pc", "SR Parent C")
    create("c1", "SR C cancelled", status="${s_cancelled}", parent="${pc}")
    patch("c1", status_id="${s_done}")
    closed_by_automation("pc")
    get("pc")

    # A task created closed completes its parent; moving the last open child away completes the old one.
    create("pd", "SR Parent D")
    create("d1", "SR D done", status="${s_done}", parent="${pd}")
    get("pd")
    closed_by_automation("pd")
    create("pe", "SR Parent E")
    create("e1", "SR E done", status="${s_done}", parent="${pe}")
    closed_by_automation("pe")
    create("pf", "SR Parent F")
    create("f1", "SR F done", status="${s_done}", parent="${pf}")
    closed_by_automation("pf")
    patch("pf", status_id="${s_todo}")  # reopen; f1 stays done
    create("f2", "SR F open", parent="${pf}")
    patch("f2", parent_task_id="${root}")  # pf's children are all closed again
    closed_by_automation("pf")
    get("pf")
    # A closed task joining a parent whose other children are all closed completes it.
    create("pg", "SR Parent G")
    create("g1", "SR G cancelled", status="${s_cancelled}", parent="${pg}")
    create("loose", "SR Loose done", status="${s_done}")
    patch("loose", parent_task_id="${pg}")
    closed_by_automation("pg")
    get("pg")

    # Bulk: each item's own write runs the automation.
    create("ph", "SR Parent H")
    create("h1", "SR H one", parent="${ph}")
    create("h2", "SR H two", parent="${ph}")
    http("POST", TASKS + "/bulk", body={"updates": [
        {"id": "${h1}", "expected_version": 0, "status_id": "${s_done}"},
        {"id": "${h2}", "expected_version": 0, "status_id": "${s_done}"},
    ]})
    versions["h1"] += 1
    versions["h2"] += 1
    closed_by_automation("ph")
    http("POST", TASKS + "/bulk", body={"updates": [
        {"id": "${h1}", "expected_version": versions["h1"], "parent_task_id": "${h1}"},
    ]})
    http("POST", TASKS + "/bulk", body={"updates": [
        {"id": "${h2}", "expected_version": versions["h2"], "parent_task_id": None},
    ]})
    versions["h2"] += 1

    # Project switches off: no rule A, no rule B.
    http("PATCH", WS + "/projects/${flags}", body={"name": "SR Flags", "key": "SRF", "color": "#446688",
                                                   "expected_version": 0, "auto_close_parent": False,
                                                   "auto_close_sub_issues": False})
    create("fp", "SR Flags parent", status="${f_todo}", project="${flags}")
    create("fc", "SR Flags child", status="${f_todo}", project="${flags}", parent="${fp}")
    create("fc2", "SR Flags child two", status="${f_todo}", project="${flags}", parent="${fp}")
    patch("fc", status_id="${f_done}")
    patch("fc2", status_id="${f_done}")
    patch("fp", status_id="${f_todo}", title="SR Flags parent renamed")
    create("fq", "SR Flags parent two", status="${f_todo}", project="${flags}")
    create("fq1", "SR Flags open child", status="${f_todo}", project="${flags}", parent="${fq}")
    patch("fq", status_id="${f_cancelled}")
    get("fq1")
    get("fp")

    # Hidden parents: a sub-issue of a private task lists as top level for the member.
    create("priv_child", "SR Child of private", parent="${priv_task}")
    get("priv_child", header=MEMBER)
    get("priv_child")
    http("GET", TASKS + "?parent_task_id=${priv_task}", header=MEMBER)
    # Trash a parent: its subtree goes with it, and the trash counts it.
    create("tp", "SR Trash parent")
    create("tc", "SR Trash child", parent="${tp}")
    create("tg", "SR Trash grandchild", parent="${tc}")
    http("DELETE", TASKS + "/${tp}?expected_version=0")
    http("GET", TASKS + "/trash")
    http("GET", TASKS + "/trash/${tp}")
    get("tg")
    http("POST", TASKS + "/${tc}/restore", body={"expected_version": 1})
    get("tc")
    http("POST", TASKS + "/${tp}/restore", body={"expected_version": 1})
    get("tg")


def relations():
    base()
    http("POST", WS + "/projects", body={"name": "RL Private", "key": "RLP", "color": "#224466", "private": True},
         capture={"priv": "/id"})
    statuses("${priv}", "p_")

    def rel(task, kind, other, header=OWNER, capture=None):
        http("POST", TASKS + "/${%s}/relations" % task, header=header, body={"type": kind, "task_id": other},
             capture=capture)

    def listing(task, header=OWNER):
        http("GET", TASKS + "/${%s}/relations" % task, header=header)

    for name in ["a", "b", "c", "d", "e", "f", "g"]:
        create(name, "RL " + name.upper())
    create("secret", "RL Secret", status="${p_todo}", project="${priv}")

    rel("a", "blocks", "${b}", capture={"r_ab": "/id"})
    listing("b")
    listing("a")
    get("b")
    rel("a", "blocks", "${b}")
    rel("b", "blocks", "${a}")
    rel("b", "related", "${a}", capture={"r_ab2": "/id"})
    listing("a")
    rel("a", "blocked_by", "${c}", capture={"r_ca": "/id"})
    rel("d", "related", "${c}", capture={"r_cd": "/id"})
    rel("c", "related", "${d}")
    rel("c", "blocks", "${d}", capture={"r_cd2": "/id"})
    listing("c")
    rel("a", "blocks", "${secret}", capture={"r_secret": "/id"})

    # Errors: self, the duplicate type, bad bodies, bad ids, missing tasks.
    rel("a", "related", "${a}")
    rel("a", "duplicate", "${b}")
    rel("a", "blocks", MISSING)
    rel("a", "blocks", "not-a-uuid")
    http("POST", TASKS + "/" + MISSING + "/relations", body={"type": "blocks", "task_id": "${b}"})
    http("POST", TASKS + "/not-a-uuid/relations", body={"type": "blocks", "task_id": "${b}"})
    http("POST", TASKS + "/${a}/relations", text='{"type":"blocks"}')
    http("POST", TASKS + "/${a}/relations", text='{"type":"blocks","task_id":"${b}","note":1}')
    http("POST", TASKS + "/${a}/relations", text='{"type":"BLOCKS","task_id":"${b}"}')
    http("POST", TASKS + "/${a}/relations", text='{"type":')
    http("POST", TASKS + "/${a}/relations", header={"authorization": "Bearer ${tok_owner}", "content-type": "text/plain"},
         text=None)
    steps[-1]["text"] = '{"type":"blocks","task_id":"${b}"}'
    http("POST", TASKS + "/${a}/relations", header={}, text='{"type":')
    http("POST", TASKS + "/${a}/relations", header={}, body={"type": "blocks", "task_id": "${b}"})
    http("GET", TASKS + "/${a}/relations", header={})
    http("DELETE", TASKS + "/${a}/relations/${r_ca}", header={})
    http("GET", "/api/v1/workspaces/not-a-workspace/tasks/${a}/relations")
    http("GET", "/api/v1/workspaces/" + MISSING + "/tasks/${a}/relations")
    http("GET", TASKS + "/" + MISSING + "/relations")
    http("GET", TASKS + "/nope/relations")

    # Members see only what their projects allow; guests and outsiders see nothing.
    listing("a", header=MEMBER)
    listing("secret", header=MEMBER)
    rel("b", "related", "${secret}", header=MEMBER)
    rel("e", "related", "${f}", header=MEMBER, capture={"r_ef": "/id"})
    http("DELETE", TASKS + "/${a}/relations/${r_secret}", header=MEMBER)
    listing("a", header=ADMIN)
    listing("a", header=GUEST)
    rel("a", "related", "${g}", header=GUEST)
    http("DELETE", TASKS + "/${a}/relations/${r_ca}", header=GUEST)
    listing("a", header=OUTSIDER)
    rel("a", "related", "${g}", header=OUTSIDER)
    http("DELETE", TASKS + "/${a}/relations/${r_ca}", header=OUTSIDER)
    http("DELETE", TASKS + "/${e}/relations/${r_ef}", header=MEMBER)

    # Deletes: from either side, twice, bad ids.
    http("DELETE", TASKS + "/${c}/relations/${r_ca}")
    http("DELETE", TASKS + "/${c}/relations/${r_ca}")
    http("DELETE", TASKS + "/${a}/relations/nope")
    http("DELETE", TASKS + "/${a}/relations/" + MISSING)
    http("DELETE", TASKS + "/nope/relations/${r_ab2}")
    http("DELETE", TASKS + "/${g}/relations/${r_ab2}")
    listing("a")

    # Duplicates: a duplicate pair blocks other relations; deleting the relation unmarks the duplicate.
    patch("e", duplicate_of_id="${f}")
    listing("f")
    rel("f", "related", "${e}")
    rel("e", "blocks", "${f}")
    http("GET", TASKS + "/${f}/relations", capture={"r_dup": "/0/id"})
    # Marking the canonical re-points its duplicate.
    patch("f", duplicate_of_id="${g}")
    listing("g")
    get("e")
    http("GET", TASKS + "/${g}/relations", capture={"r_dup_e": "/0/id", "r_dup_f": "/1/id"})
    http("DELETE", TASKS + "/${g}/relations/${r_dup_f}")
    versions["f"] += 1
    get("f")
    listing("g")
    http("DELETE", TASKS + "/${e}/relations/${r_dup_e}")
    versions["e"] += 1
    get("e")

    # A relation to a trashed task is hidden until the task is restored.
    http("DELETE", TASKS + "/${d}?expected_version=0")
    listing("c")
    listing("d")
    rel("c", "blocks", "${d}")
    http("DELETE", TASKS + "/${c}/relations/${r_cd2}")
    http("POST", TASKS + "/${d}/restore", body={"expected_version": 1})
    listing("c")
    get("c")
    # The blocked flag follows the blocker's status.
    rel("g", "blocks", "${c}")
    get("c")
    patch("g", status_id="${s_done}")
    get("c")
    http("GET", TASKS + "/${g}/activity")


def main():
    which = sys.argv[1] if len(sys.argv) > 1 else ""
    if which == "subissues":
        subissues()
    elif which == "relations":
        relations()
    else:
        sys.exit("usage: d3-subrel.py subissues|relations")
    json.dump({"version": 1, "name": "d3-" + which, "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
              sys.stdout, indent=1, ensure_ascii=False)
    print()


main()
