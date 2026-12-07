#!/usr/bin/env python3
"""Writes d3-tasks.json: task writes (create, update, bulk, reorder, delete, restore, purge, empty trash) and GETs
of their results, through the task routes.

Base: d3-prep.sh (sqlite or pg). The scenario makes its own tasks in the seed project and in projects it creates.
Task versions start at 0 and are counted here, so every write names the version it expects.

    python3 d3-tasks.py > d3-tasks.json
"""
import json

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
ADMIN_ID = "01a23dc1-0000-7000-8000-00000000d3a1"
GUEST_ID = "01a23dc1-0000-7000-8000-00000000d3a2"
OUTSIDER_ID = "01a23dc1-0000-7000-8000-00000000d3a3"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row has
WS = "/api/v1/workspaces/${ws}"
TASKS = WS + "/tasks"
steps = []
versions = {}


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


def roles(method, path, body=None, who=(MEMBER, ADMIN, GUEST, OUTSIDER, None)):
    for header in who:
        http(method, path, header=header, body=body)


def statuses(project, prefix):
    names = ["backlog", "todo", "progress", "done", "cancelled", "duplicate"]
    http("GET", WS + "/projects/" + project + "/statuses",
         capture={prefix + name: "/items/%d/id" % i for i, name in enumerate(names)})


def base(title, project="${project}", status="${s_todo}", **extra):
    body = {"project_id": project, "status_id": status, "title": title}
    body.update(extra)
    return body


def create(name, title, header=OWNER, **extra):
    http("POST", TASKS, header=header, body=base(title, **extra), capture={name: "/id"})
    versions[name] = 0


def patch(name, header=OWNER, bump=True, **changes):
    body = {"expected_version": versions[name]}
    body.update(changes)
    http("PATCH", TASKS + "/${%s}" % name, header=header, body=body)
    if bump:
        versions[name] += 1


def get(name):
    http("GET", TASKS + "/${%s}" % name)


def main():
    http("GET", WS + "/projects?limit=100", capture={"project": "/items/0/id"})
    statuses("${project}", "s_")
    http("POST", WS + "/projects/${project}/labels", body={"name": "WR Bug", "color": "#ff0000"}, capture={"l_bug": "/id"})
    http("POST", WS + "/projects/${project}/labels", body={"name": "WR Ops", "color": "#00ff00"}, capture={"l_ops": "/id"})
    http("POST", WS + "/projects/${project}/milestones", body={"name": "WR Launch"}, capture={"m_launch": "/id"})
    http("POST", WS + "/projects/${project}/cycles",
         body={"starts_at": "2031-03-01T00:00:00.000Z", "ends_at": "2031-03-08T00:00:00.000Z"}, capture={"cyc": "/id"})
    # A second project to move tasks to: a label and a milestone with the same names.
    http("POST", WS + "/projects", body={"name": "WR Move", "key": "WRM", "color": "#224466"}, capture={"p2": "/id"})
    statuses("${p2}", "t_")
    http("POST", WS + "/projects/${p2}/labels", body={"name": "wr bug", "color": "#ff0000"}, capture={"l2_bug": "/id"})
    http("POST", WS + "/projects/${p2}/milestones", body={"name": "WR Launch"}, capture={"m2_launch": "/id"})
    # A private project nobody else sees.
    http("POST", WS + "/projects", body={"name": "WR Private", "key": "WRP", "color": "#224466", "private": True},
         capture={"priv": "/id"})
    statuses("${priv}", "v_")

    # ---- create -------------------------------------------------------------------------------------------
    create("t1", "  Ship release  ", assignee_ids=[ADMIN_ID], label_ids=["${l_bug}"], estimate=3,
           due_start_at="2029-12-30T00:00:00Z", due_at="2030-01-02T12:30:00Z", source_url="https://example.com/issues/1",
           description="Hello **world**", priority="high", milestone_id="${m_launch}", cycle_id="${cyc}")
    get("t1")
    create("t2", "Rich", description_json=[{"type": "paragraph", "content": [{"type": "text", "text": "Rich", "styles": {}}]}],
           label_ids=["${l_bug}", "${l_ops}"], milestone_id="${m_launch}", cycle_id="${cyc}")
    create("t3", "By member", header=MEMBER, assignee_ids=[ADMIN_ID], status="${s_backlog}", position=7)
    create("t4", "Closed on create", status="${s_done}")
    create("sub", "Sub-issue", parent_task_id="${t1}")
    roles("POST", TASKS, body=base("By role"), who=(GUEST, OUTSIDER, None))
    http("POST", TASKS, body=base("x", project="${priv}", status="${v_todo}"), header=MEMBER)
    http("POST", TASKS, text="{")
    http("POST", TASKS, header=None, text="{")
    http("POST", TASKS, body={"project_id": "${project}", "title": "no status"})
    http("POST", TASKS, body=base("x", colour="red"))
    http("POST", TASKS, body=base("x", assignee_ids=None))
    http("POST", TASKS, body=base("x", estimate=1.5))
    http("POST", TASKS, body=base("x", due_at="tomorrow"))
    http("POST", TASKS, body=base("x", project="nope"))
    http("POST", TASKS, body=base("x", project=MISSING))
    http("POST", TASKS, body=base("x", status="${t_todo}"))
    for bad in [dict(title="   "), dict(title="x" * 501), dict(priority="huge"), dict(source_url="javascript:alert(1)"),
                dict(source_url="https://exa mple.com"), dict(description="a", description_json=[]),
                dict(due_start_at="2030-01-03T00:00:00Z", due_at="2030-01-02T00:00:00Z"),
                dict(due_start_at="2030-01-03T00:00:00Z"), dict(estimate=1001), dict(estimate=-1),
                dict(assignee_ids=[GUEST_ID]), dict(assignee_ids=[OUTSIDER_ID]), dict(assignee_ids=[ADMIN_ID, ADMIN_ID]),
                dict(assignee_ids=["nope"]), dict(label_ids=["${l2_bug}"]), dict(label_ids=["${l_bug}", "${l_bug}"]),
                dict(milestone_id="${m2_launch}"), dict(cycle_id=MISSING), dict(status="${s_duplicate}"),
                dict(parent_task_id=MISSING), dict(parent_task_id="nope")]:
        title = bad.pop("title", "x")
        http("POST", TASKS, body=base(title, **bad))

    # ---- update -------------------------------------------------------------------------------------------
    patch("t1", title="Second title", priority="urgent", due_at="2030-01-03T12:30:00Z", estimate=5)
    patch("t1", bump=False, title="Lost", expected_version=0)
    patch("t1", due_at=None, estimate=None, source_url=None, milestone_id=None, cycle_id=None)
    patch("t1", header=MEMBER, priority="low", source_url="https://example.com/issues/2", position=3)
    patch("t1", assignee_ids=[ADMIN_ID], label_ids=[],
          description_json=[{"type": "paragraph", "content": [{"type": "text", "text": "Now rich", "styles": {}}]}])
    patch("t1", description="Back to *markdown*", status_id="${s_progress}", milestone_id="${m_launch}")
    patch("t1", due_start_at="2030-02-01T00:00:00Z", due_at="2030-02-03T00:00:00Z")
    patch("t1", recurrence={"frequency": "weekly", "interval": 2, "weekdays": ["mon", "fri"], "base": "due"})
    patch("t1", recurrence=None)
    patch("t1", parent_task_id="${t2}")
    patch("t1", parent_task_id=None)
    for bad in [dict(source_url="javascript:alert(1)"), dict(estimate=1001), dict(title=" "),
                dict(description="a", description_json=[]), dict(due_start_at="2031-01-01T00:00:00Z"),
                dict(assignee_ids=[GUEST_ID]), dict(label_ids=["${l2_bug}"]), dict(status_id="${s_duplicate}"),
                dict(milestone_id="${m2_launch}"), dict(cycle_id=MISSING), dict(priority="huge"),
                dict(recurrence={"frequency": "daily", "interval": 0, "base": "due"}),
                dict(parent_task_id="${t1}"), dict(duplicate_of_id="${t1}", status_id="${s_todo}"),
                dict(status_id="${t_todo}"), dict(project_id=MISSING),
                dict(status_id="nope"), dict(assignee_ids=["nope"])]:
        patch("t1", bump=False, **bad)
    patch("t1", header=MEMBER, bump=False, project_id="${priv}")
    for text in ['{"title":"x"}', '{"expected_version":-1}', '{"expected_version":0,"estimate":1.5}',
                 '{"expected_version":0,"recurrence":{"frequency":"hourly","interval":1,"base":"due"}}',
                 '{"expected_version":0,"recurrence":{"frequency":"daily","interval":1}}',
                 '{"expected_version":0,"recurrence":{"frequency":"daily","interval":1,"base":"due","x":1}}',
                 '{"expected_version":0,"recurrence":{"frequency":"daily","interval":70000,"base":"due"}}',
                 '{"expected_version":0,"recurrence":{"frequency":"weekly","interval":1,"weekdays":["xyz"],"base":"due"}}',
                 '{"expected_version":0,"assignee_ids":"x"}', '{"expected_version":0,"due_at":"tomorrow"}', '[]']:
        http("PATCH", TASKS + "/${t1}", text=text)
    http("PATCH", TASKS + "/${t1}", header=None, text='{"title":"x"}')
    roles("PATCH", TASKS + "/${t1}", body={"expected_version": versions["t1"], "title": "By role"},
          who=(GUEST, OUTSIDER, None))
    http("PATCH", TASKS + "/nope", body={"expected_version": 0})
    http("PATCH", TASKS + "/" + MISSING, body={"expected_version": 0})
    http("PATCH", "/api/v1/workspaces/nope/tasks/${t1}", body={"expected_version": 0})
    get("t1")
    http("GET", TASKS + "/${t1}/activity")
    # A move to another project maps the status, labels and milestone, leaves the cycle and renumbers.
    patch("t2", project_id="${p2}")
    get("t2")
    patch("t2", project_id="${project}", status_id="${s_backlog}")
    http("GET", TASKS + "/${t2}/activity")
    # Duplicates follow duplicate_of_id.
    patch("t3", duplicate_of_id="${t4}")
    patch("t3", duplicate_of_id=None)
    patch("t3", header=MEMBER, status_id="${s_done}")

    # ---- bulk ---------------------------------------------------------------------------------------------
    B = TASKS + "/bulk"

    def item(name, **changes):
        body = {"id": "${%s}" % name, "expected_version": versions[name]}
        body.update(changes)
        return body

    http("POST", B, body={"updates": [item("t4", priority="high"), item("t3", title="Bulk renamed",
                                                                        assignee_ids=[], label_ids=["${l_ops}"])]})
    versions["t4"] += 1
    versions["t3"] += 1
    http("POST", B, body={"updates": [item("t4", priority="low"), dict(item("t3", title="Lost"), expected_version=0)]})
    http("POST", B, body={"updates": []})
    http("POST", B, body={"updates": [item("t4"), item("t4")]})
    http("POST", B, body={"updates": [{"id": "nope", "expected_version": 0}]})
    http("POST", B, body={"updates": [{"id": MISSING, "expected_version": 0}]})
    http("POST", B, body={"updates": [item("t4", title=" ")]})
    http("POST", B, body={"updates": [{"id": MISSING, "expected_version": 0}] * 101})
    http("POST", B, body={"updates": [{"id": "${t4}"}]})
    http("POST", B, body={"updates": [dict(item("t4"), description_json=[])]})
    http("POST", B, body={"updates": [None]})
    http("POST", B, body={"updates": None})
    http("POST", B, header=None, body={"updates": [{"id": "x"}]})
    roles("POST", B, body={"updates": [item("t4", priority="none")]}, who=(GUEST, OUTSIDER, None))
    http("POST", B, header=MEMBER, body={"updates": [item("t4", priority="none", description="From bulk"),
                                                     item("sub", parent_task_id=None)]})
    versions["t4"] += 1
    versions["sub"] += 1

    # ---- reorder ------------------------------------------------------------------------------------------
    R = TASKS + "/reorder"
    http("POST", R, body={"items": [{"id": "${t4}", "expected_version": versions["t4"], "position": 9},
                                    {"id": "${t3}", "expected_version": versions["t3"], "position": 8}]})
    versions["t4"] += 1
    versions["t3"] += 1
    http("POST", R, body={"items": [{"id": "${t4}", "expected_version": versions["t4"], "position": 1},
                                    {"id": "${t3}", "expected_version": 0, "position": 2}]})
    http("POST", R, body={"items": []})
    http("POST", R, body={"items": [{"id": "${t4}", "position": 1}]})
    http("POST", R, body={"items": [{"id": "${t4}", "expected_version": 0, "position": 1}] * 2})
    http("POST", R, body={"items": [{"id": "nope", "expected_version": 0, "position": 1}]})
    roles("POST", R, body={"items": [{"id": "${t4}", "expected_version": versions["t4"], "position": 1}]},
          who=(GUEST, OUTSIDER, None))
    http("GET", TASKS + "/${t4}/activity")

    # ---- delete, restore, purge ---------------------------------------------------------------------------
    create("par", "Parent")
    create("kid", "Kid", parent_task_id="${par}")
    create("kid2", "Kid two", parent_task_id="${par}", status="${s_done}")
    http("DELETE", TASKS + "/${par}")
    http("DELETE", TASKS + "/${par}?expected_version=x")
    http("DELETE", TASKS + "/${par}?expected_version=0&x=1")
    http("DELETE", TASKS + "/${par}?expected_version=9")
    roles("DELETE", TASKS + "/${par}?expected_version=0", who=(GUEST, OUTSIDER, None))
    http("DELETE", TASKS + "/nope?expected_version=0")
    http("DELETE", TASKS + "/" + MISSING + "?expected_version=0")
    http("DELETE", TASKS + "/${par}?expected_version=0", header=MEMBER)
    for name in ("par", "kid", "kid2"):
        versions[name] += 1
    http("DELETE", TASKS + "/${par}?expected_version=1")
    http("GET", TASKS + "/trash")
    get("par")
    # The kid alone: its parent is still in the trash, so it comes back top-level.
    http("POST", TASKS + "/${kid}/restore", body={"expected_version": 0})
    http("POST", TASKS + "/${kid}/restore", body={})
    http("POST", TASKS + "/${kid}/restore", text="{")
    roles("POST", TASKS + "/${kid}/restore", body={"expected_version": 1}, who=(GUEST, OUTSIDER, None))
    http("POST", TASKS + "/nope/restore", body={"expected_version": 1})
    http("POST", TASKS + "/${kid}/restore", body={"expected_version": 1})
    versions["kid"] += 1
    http("POST", TASKS + "/${kid}/restore", body={"expected_version": versions["kid"]})
    http("GET", TASKS + "/${kid}/activity")
    http("POST", TASKS + "/${par}/restore", body={"expected_version": 1}, header=MEMBER)
    versions["par"] += 1
    versions["kid2"] += 1
    get("par")
    # Delete forever: live tasks conflict, members may not, owners and admins may.
    http("DELETE", TASKS + "/${par}/permanent")
    http("DELETE", TASKS + "/${par}?expected_version=%d" % versions["par"])
    roles("DELETE", TASKS + "/${par}/permanent", who=(MEMBER, GUEST, OUTSIDER, None))
    http("DELETE", TASKS + "/nope/permanent")
    http("DELETE", TASKS + "/" + MISSING + "/permanent")
    http("DELETE", TASKS + "/${par}/permanent", header=ADMIN)
    http("DELETE", TASKS + "/${par}/permanent")
    http("GET", TASKS + "/trash")
    http("GET", TASKS + "/${kid}/activity")

    # ---- empty trash --------------------------------------------------------------------------------------
    E = TASKS + "/trash/empty"
    http("DELETE", TASKS + "/${t3}?expected_version=%d" % versions["t3"])
    http("POST", WS + "/projects", body={"name": "WR Trash", "key": "WRT", "color": "#224466"}, capture={"p3": "/id"})
    statuses("${p3}", "u_")
    create("gone1", "Gone one", project="${p3}", status="${u_todo}")
    create("gone2", "Gone two", project="${p3}", status="${u_todo}")
    http("DELETE", WS + "/projects/${p3}?expected_version=0")
    roles("POST", E, who=(MEMBER, GUEST, OUTSIDER, None))
    http("POST", E, header=ADMIN)
    http("POST", E)
    http("GET", TASKS + "/trash")
    http("GET", WS + "/projects/trash")

    # ---- github links -------------------------------------------------------------------------------------
    http("GET", TASKS + "/${t1}/github-links")
    roles("GET", TASKS + "/${t1}/github-links", who=(MEMBER, GUEST, OUTSIDER, None))
    http("GET", TASKS + "/nope/github-links")
    http("GET", TASKS + "/${t3}/github-links")

    json.dump({"version": 1, "name": "d3-tasks", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps},
              open(__file__.replace(".py", ".json"), "w"), indent=1, ensure_ascii=False)


main()
