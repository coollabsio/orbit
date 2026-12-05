#!/usr/bin/env python3
"""Writes the D3-SOCIAL scenarios: d3-comments-notifications.json, d3-time-entries.json and d3-views.json.

Base: d3-prep.sh (sqlite or pg). Each scenario makes its own tasks in the seed project (Foundation, which shows the
time tracking field) and in projects it creates, then covers every route of its area: success paths, data
variants, every error branch (no session, bad ids, malformed bodies, validation, stale versions, forbidden for
member/guest/outsider, not found).

    python3 d3-social.py     # writes the three files next to this script
"""
import json
import os

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
NOBODY = None
WS = "/api/v1/workspaces/${ws}"
ADMIN_ID = "01a23dc1-0000-7000-8000-00000000d3a1"
GUEST_ID = "01a23dc1-0000-7000-8000-00000000d3a2"
OUTSIDER_ID = "01a23dc1-0000-7000-8000-00000000d3a3"
MISSING = "01a23dc1-0000-7000-8000-0000000000ff"  # a v7 id no row has
FOREIGN_WS = "/api/v1/workspaces/" + MISSING
EVERYONE = [("owner", OWNER), ("member", MEMBER), ("admin", ADMIN), ("guest", GUEST), ("outsider", OUTSIDER)]


class Scenario:
    def __init__(self, name):
        self.name = name
        self.steps = []

    def http(self, method, path, header=OWNER, body=None, capture=None, raw=None, content_type=None):
        step = {"kind": "http", "method": method, "path": path}
        headers = dict(header or {})
        if content_type:
            headers["content-type"] = content_type
        if headers:
            step["header"] = headers
        if body is not None:
            step["json"] = body
        if raw is not None:
            step["text"] = raw
        if capture:
            step["capture"] = capture
        self.steps.append(step)

    def every_caller(self, method, path, body=None):
        """The route as each role, and without a session."""
        for _, header in EVERYONE:
            self.http(method, path, header, body)
        self.http(method, path, NOBODY, body)

    def base(self):
        """The seed project and its first status; owner and member ids from tasks they create."""
        self.http("GET", WS + "/projects?limit=100", capture={"project": "/items/0/id"})
        self.http("GET", WS + "/projects/${project}/statuses", capture={"status": "/items/0/id"})

    def task(self, key, title, header=OWNER, capture=None, **body):
        body = {"project_id": "${project}", "status_id": "${status}", "title": title, **body}
        self.http("POST", WS + "/tasks", header, body, capture={key: "/id", **(capture or {})})

    def write(self):
        path = os.path.join(os.path.dirname(os.path.abspath(__file__)), self.name + ".json")
        with open(path, "w") as out:
            json.dump({"version": 1, "name": self.name, "origin": "http://127.0.0.1:8888", "vars": {},
                       "steps": self.steps}, out, indent=1)
            out.write("\n")


def paragraph(*inline):
    return {"type": "paragraph", "props": {}, "content": list(inline), "children": []}


def text(value):
    return {"type": "text", "text": value, "styles": {}}


def mention(user):
    return {"type": "mention", "props": {"userId": user, "name": "someone"}}


def comments_notifications():
    s = Scenario("d3-comments-notifications")
    s.base()
    s.task("t1", "S3 Commented", capture={"owner_id": "/creator_id"})
    s.task("t2", "S3 Other")
    s.task("tm", "S3 Member task", header=MEMBER, capture={"member_id": "/creator_id"})
    C = WS + "/tasks/${t1}/comments"

    # who may read comments, and the path ids
    s.every_caller("GET", C)
    s.http("GET", WS + "/tasks/not-an-id/comments")
    s.http("GET", WS + "/tasks/" + MISSING + "/comments")
    s.http("GET", FOREIGN_WS + "/tasks/${t1}/comments")
    s.http("GET", "/api/v1/workspaces/nope/tasks/${t1}/comments")

    # malformed and invalid bodies
    s.http("POST", C, body={})
    s.http("POST", C, body={"body": "x", "body_json": [paragraph(text("x"))]})
    s.http("POST", C, body={"body": "   "})
    s.http("POST", C, body={"body": "x" * 100_001})
    s.http("POST", C, body={"body_json": []})
    s.http("POST", C, body={"body_json": [paragraph(text("   "))]})
    s.http("POST", C, body={"body_json": [paragraph()]})
    s.http("POST", C, body={"body_json": "text"})
    s.http("POST", C, body={"body": 5})
    s.http("POST", C, body={"body": "x", "extra": 1})
    s.http("POST", C, body={"body": "x", "mentioned_user_ids": None})
    s.http("POST", C, body={"body": "x", "mentioned_user_ids": ["bad"]})
    s.http("POST", C, body={"body": "x", "mentioned_user_ids": ["${member_id}", "${member_id}"]})
    s.http("POST", C, body={"body": "x", "mentioned_user_ids": [OUTSIDER_ID]})
    s.http("POST", C, body={"body": "x", "mentioned_user_ids": [GUEST_ID]})
    s.http("POST", C, body={"body": "x", "parent_id": "bad"})
    s.http("POST", C, body={"body": "x", "parent_id": MISSING})
    s.http("POST", C, body={"body": "x", "time": {}})
    s.http("POST", C, body={"body": "x", "time": {"minutes": None}})
    s.http("POST", C, body={"body": "x", "time": {"minutes": 5, "extra": 1}})
    s.http("POST", C, body={"body": "x", "time": {"minutes": 0}})
    s.http("POST", C, body={"body": "x", "time": {"minutes": 30, "worked_on": "2026-02-30"}})
    s.http("POST", C, raw='{"body": "x"}', content_type="text/plain")
    s.http("POST", C, NOBODY, body={"body": "x"})
    s.http("POST", C, OUTSIDER, body={"body": "x"})
    s.http("POST", C, GUEST, body={"body": "x"})

    # comments that land, with their mentions
    s.http("POST", C, body={"body": "  First, for @member  ", "mentioned_user_ids": ["${member_id}", "${owner_id}"]},
           capture={"c1": "/id"})
    s.http("POST", C, body={"body_json": [paragraph(text("\n")), paragraph(text("  hey "), mention("${member_id}"),
                                                                            mention(OUTSIDER_ID), text(" there  ")),
                                          paragraph()]}, capture={"c2": "/id"})
    s.http("POST", C, body={"body_json": [{"type": "image", "props": {"url": "https://example.com/a.png"},
                                           "children": []}]})
    s.http("POST", C, body={"body_json": [paragraph(text("**bold** "), {"type": "link", "href": "https://example.com",
                                                                        "content": [text("link")]}),
                                          {"type": "heading", "props": {"level": 2}, "content": [text("Head")],
                                           "children": []},
                                          {"type": "checkListItem", "props": {"checked": True},
                                           "content": [text("done")], "children": []}]})
    s.http("POST", C, MEMBER, body={"body": "Member reply", "parent_id": "${c1}"}, capture={"c3": "/id"})
    s.http("POST", C, MEMBER, body={"body": "Member note", "mentioned_user_ids": [ADMIN_ID]}, capture={"c4": "/id"})
    s.http("POST", C, ADMIN, body={"body": "Admin note", "mentioned_user_ids": ["${member_id}"]})
    s.http("POST", WS + "/tasks/${t2}/comments", body={"body": "Reply across tasks", "parent_id": "${c1}"})
    s.http("POST", C, body={"body": "spent an hour", "time": {"minutes": 60, "worked_on": "2026-11-10"}},
           capture={"c5": "/id"})
    s.http("POST", C, MEMBER, body={"body_json": [paragraph(text("spent"))], "time": {"minutes": 15}})
    s.http("GET", WS + "/tasks/${t1}/time-entries")

    # pages
    s.http("GET", C)
    s.http("GET", C, MEMBER)
    s.http("GET", C + "?limit=2", capture={"cur": "/next_cursor"})
    s.http("GET", C + "?limit=2&cursor=${cur}", capture={"cur2": "/next_cursor"})
    s.http("GET", C + "?limit=2&cursor=${cur2}")
    s.http("GET", WS + "/tasks/${t2}/comments?cursor=${cur}")
    for query in ["limit=0", "limit=1000", "limit=-1", "limit=x", "cursor=zz", "cursor=abc", "other=1",
                  "limit=1&limit=2"]:
        s.http("GET", C + "?" + query)

    # edits
    P = C + "/${c1}"
    s.http("PATCH", P, body={"body": "edited"})
    s.http("PATCH", P, body={"body": "edited", "expected_version": -1})
    s.http("PATCH", P, body={"body": "edited", "expected_version": 3})
    s.http("PATCH", P, body={"expected_version": 0})
    s.http("PATCH", P, body={"body": " ", "expected_version": 0})
    s.http("PATCH", P, MEMBER, body={"body": "not mine", "expected_version": 0})
    s.http("PATCH", P, ADMIN, body={"body": "not mine", "expected_version": 0})
    s.http("PATCH", P, OUTSIDER, body={"body": "x", "expected_version": 0})
    s.http("PATCH", P, NOBODY, body={"body": "x", "expected_version": 0})
    s.http("PATCH", C + "/bad", body={"body": "x", "expected_version": 0})
    s.http("PATCH", C + "/" + MISSING, body={"body": "x", "expected_version": 0})
    s.http("PATCH", WS + "/tasks/${t2}/comments/${c1}", body={"body": "x", "expected_version": 0})
    s.http("PATCH", P, body={"body_json": [paragraph(text("now with "), mention("${member_id}"), mention(ADMIN_ID))],
                             "expected_version": 0})
    s.http("PATCH", P, body={"body": "markdown again", "expected_version": 1})
    s.http("PATCH", C + "/${c3}", MEMBER, body={"body_json": [paragraph(mention("${owner_id}"))], "expected_version": 0})

    # deletes
    D = C + "/${c4}"
    s.http("DELETE", D)
    s.http("DELETE", D + "?expected_version=x")
    s.http("DELETE", D + "?expected_version=4")
    s.http("DELETE", C + "/${c1}?expected_version=2", MEMBER)
    s.http("DELETE", D + "?expected_version=0", GUEST)
    s.http("DELETE", D + "?expected_version=0", NOBODY)
    s.http("DELETE", C + "/" + MISSING + "?expected_version=0")
    s.http("DELETE", D + "?expected_version=0")
    s.http("DELETE", D + "?expected_version=0")
    s.http("DELETE", C + "/${c3}?expected_version=1", MEMBER)
    s.http("DELETE", C + "/${c5}?expected_version=0", ADMIN)
    s.http("GET", WS + "/tasks/${t1}/time-entries")
    s.http("GET", C)

    # a mention of someone who does not see a private project tells them nothing
    s.http("POST", WS + "/projects", body={"name": "S3 Private", "key": "S3PRIV", "color": "#112233", "private": True},
           capture={"private": "/id"})
    s.http("GET", WS + "/projects/${private}/statuses", capture={"pstatus": "/items/0/id"})
    s.http("POST", WS + "/tasks", body={"project_id": "${private}", "status_id": "${pstatus}", "title": "S3 Secret"},
           capture={"tp": "/id"})
    s.http("POST", WS + "/tasks/${tp}/comments", body={"body": "psst", "mentioned_user_ids": ["${member_id}"]})
    s.http("GET", WS + "/tasks/${tp}/comments", MEMBER)

    # the inbox
    N = WS + "/notifications"
    s.every_caller("GET", N)
    s.http("GET", FOREIGN_WS + "/notifications")
    s.http("GET", N + "?unread=true", MEMBER)
    s.http("GET", N + "?unread=false&limit=2", MEMBER, capture={"ncur": "/next_cursor", "n1": "/items/0/id"})
    s.http("GET", N + "?unread=false&limit=2&cursor=${ncur}", MEMBER)
    s.http("GET", N + "?unread=true&limit=2&cursor=${ncur}", MEMBER)
    for query in ["unread=yes", "limit=0", "limit=-3", "cursor=00", "other=1", "unread=true&unread=false"]:
        s.http("GET", N + "?" + query, MEMBER)
    R = N + "/${n1}/read"
    s.http("POST", R, OWNER)
    s.http("POST", R, OUTSIDER)
    s.http("POST", R, NOBODY)
    s.http("POST", N + "/bad/read", MEMBER)
    s.http("POST", N + "/" + MISSING + "/read", MEMBER)
    s.http("POST", R, MEMBER)
    s.http("POST", R, MEMBER)
    s.http("GET", N + "?unread=true", MEMBER)
    s.every_caller("POST", N + "/read-all")
    s.http("POST", N + "/read-all", MEMBER)
    s.http("GET", N + "?unread=true", MEMBER)
    s.http("GET", N, ADMIN)
    s.write()


def time_entries():
    s = Scenario("d3-time-entries")
    s.base()
    s.task("t1", "S3 Timed", capture={"owner_id": "/creator_id"})
    s.task("sub", "S3 Timed sub", parent_task_id="${t1}")
    s.task("sub2", "S3 Timed sub sub", parent_task_id="${sub}")
    s.task("tm", "S3 Member timed", header=MEMBER, capture={"member_id": "/creator_id"})
    s.http("POST", WS + "/projects", body={"name": "S3 Untimed", "key": "S3UNT", "color": "#445566"},
           capture={"untimed": "/id"})
    s.http("GET", WS + "/projects/${untimed}/statuses", capture={"ustatus": "/items/0/id"})
    s.http("POST", WS + "/tasks", body={"project_id": "${untimed}", "status_id": "${ustatus}", "title": "S3 No time"},
           capture={"tn": "/id"})
    E = WS + "/tasks/${t1}/time-entries"

    s.every_caller("GET", E)
    s.http("GET", WS + "/tasks/bad/time-entries")
    s.http("GET", WS + "/tasks/" + MISSING + "/time-entries")
    s.http("GET", FOREIGN_WS + "/tasks/${t1}/time-entries")

    # bodies
    day = "2026-11-10"
    for body in [{}, {"minutes": -1}, {"minutes": 1.5}, {"minutes": 5_000_000_000}, {"minutes": "30"},
                 {"minutes": None}, {"minutes": 30, "note": None}, {"minutes": 30, "billable": None},
                 {"minutes": 30, "extra": 1}, {"minutes": 30, "worked_on": 5}]:
        s.http("POST", E, body=body)
    for body in [{"minutes": 0}, {"minutes": 1441}, {"minutes": 30, "note": "n" * 10_001},
                 {"minutes": 30, "user_id": "bad"}, {"minutes": 30, "user_id": MISSING},
                 {"minutes": 30, "user_id": OUTSIDER_ID}, {"minutes": 30, "user_id": GUEST_ID}]:
        s.http("POST", E, body={"worked_on": day, **body})
    for worked_on in [" 2026-11-10 ", "20261110", "+002026-11-10", "2026-11-10T10:00:00", "2026-11-10 10:00+05:00",
                      "2026-11-10T10:00:00Z", "2026-11-10T10:00:00z", "2026-02-30", "2025-02-29", "2024-02-29",
                      "2026-11-10T25:00", "2026-1110", "10/11/2026", "", "-000001-01-01", "+010000-01-01",
                      "2026-11-10[Europe/Paris]", "2026-11-10T10:00:00.123456789", "0000-01-01"]:
        s.http("POST", E, body={"minutes": 5, "worked_on": worked_on})
    s.http("POST", E, NOBODY, body={"minutes": 30})
    s.http("POST", E, OUTSIDER, body={"minutes": 30})
    s.http("POST", E, GUEST, body={"minutes": 30})
    s.http("POST", WS + "/tasks/${tn}/time-entries", body={"minutes": 30})
    s.http("POST", WS + "/tasks/bad/time-entries", body={"minutes": 30})

    # entries that land
    s.http("POST", E, body={"minutes": 90, "worked_on": day, "note": "  pairing  ", "billable": True},
           capture={"e_owner": "/id"})
    s.http("POST", E, body={"minutes": 30}, capture={"e_today": "/id"})
    s.http("POST", E, MEMBER, body={"minutes": 45, "worked_on": "2026-11-09"}, capture={"e_member": "/id"})
    s.http("POST", E, MEMBER, body={"minutes": 45, "worked_on": day, "user_id": "${owner_id}"})
    s.http("POST", E, ADMIN, body={"minutes": 20, "worked_on": day, "user_id": "${member_id}"},
           capture={"e_admin": "/id"})
    s.http("POST", E, body={"minutes": 1440, "worked_on": day, "user_id": ADMIN_ID})
    s.http("POST", WS + "/tasks/${sub}/time-entries", body={"minutes": 10, "worked_on": day})
    s.http("POST", WS + "/tasks/${sub2}/time-entries", MEMBER, body={"minutes": 7, "worked_on": day})
    s.http("GET", E)
    s.http("GET", E, MEMBER)
    s.http("GET", E, ADMIN)
    s.http("GET", WS + "/tasks/${sub}/time-entries")

    # edits
    U = WS + "/time-entries/${e_member}"
    s.http("PATCH", U, body={"minutes": 5})
    s.http("PATCH", U, MEMBER, body={"minutes": 0})
    s.http("PATCH", U, MEMBER, body={"minutes": -5})
    s.http("PATCH", U, MEMBER, body={"worked_on": "nope"})
    s.http("PATCH", U, MEMBER, body={"note": "x" * 10_001})
    s.http("PATCH", U, MEMBER, body={"extra": True})
    s.http("PATCH", U, MEMBER, body={"user_id": "bad"})
    s.http("PATCH", U, MEMBER, body={"expected_version": 9, "minutes": 50})
    s.http("PATCH", U, MEMBER, body={"user_id": "${owner_id}"})
    s.http("PATCH", U, MEMBER, body={"user_id": "${member_id}"})
    s.http("PATCH", U, MEMBER, body={"expected_version": 1, "minutes": 50, "worked_on": " 2026-11-08 ",
                                     "note": "  edited  ", "billable": True})
    s.http("PATCH", U, MEMBER, body={})
    s.http("PATCH", WS + "/time-entries/${e_owner}", MEMBER, body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/${e_owner}", GUEST, body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/${e_owner}", OUTSIDER, body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/${e_owner}", NOBODY, body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/bad", body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/" + MISSING, body={"minutes": 1})
    s.http("PATCH", FOREIGN_WS + "/time-entries/${e_owner}", body={"minutes": 1})
    s.http("PATCH", WS + "/time-entries/${e_admin}", ADMIN, body={"user_id": ADMIN_ID, "billable": True})
    s.http("PATCH", WS + "/time-entries/${e_admin}", ADMIN, body={"user_id": OUTSIDER_ID})
    s.http("PATCH", WS + "/time-entries/${e_owner}", body={"user_id": "${member_id}", "expected_version": 0})

    # deletes
    s.http("DELETE", WS + "/time-entries/${e_today}", MEMBER)
    s.http("DELETE", WS + "/time-entries/${e_today}", GUEST)
    s.http("DELETE", WS + "/time-entries/${e_today}", NOBODY)
    s.http("DELETE", WS + "/time-entries/bad")
    s.http("DELETE", WS + "/time-entries/${e_today}")
    s.http("DELETE", WS + "/time-entries/${e_today}")
    s.http("DELETE", WS + "/time-entries/${e_member}", MEMBER)
    s.http("GET", E)

    # a sub-issue in the trash leaves the parent's total and its entries are gone with it
    s.http("DELETE", WS + "/tasks/${sub2}?expected_version=0")
    s.http("GET", E)
    s.http("GET", WS + "/tasks/${sub2}/time-entries")
    s.http("POST", WS + "/tasks/${sub2}/time-entries", body={"minutes": 5})
    s.write()


LIST_DISPLAY = {"layout": "list", "group_by": "status", "sub_group_by": "none", "order_by": "manual",
                "order_direction": "asc", "properties": ["id", "status", "assignee", "priority", "project",
                                                         "due_date", "labels"],
                "show_completed": "all", "show_empty_groups": False, "sub_issues": "nested"}
BOARD_DISPLAY = {"layout": "board", "group_by": "priority", "sub_group_by": "assignee", "order_by": "due_date",
                 "order_direction": "desc", "properties": ["id", "status"], "show_completed": "past_week",
                 "show_empty_groups": True, "sub_issues": "flat"}


def cond(field, operator, value=None, **extra):
    node = {"field": field, "operator": operator, **extra}
    if value is not None:
        node["value"] = value
    return node


def group(op, *children):
    return {"op": op, "children": list(children)}


def state(filter_group=None, display=None):
    return {"filter": filter_group or group("and"), "display": display or LIST_DISPLAY}


def views():
    s = Scenario("d3-views")
    s.base()
    s.task("tm", "S3 Member view task", header=MEMBER, capture={"member_id": "/creator_id"})
    V = WS + "/views"

    s.every_caller("GET", V)
    s.http("GET", FOREIGN_WS + "/views")

    # states that are stored and read back
    good_states = [
        state(),
        state(group("and", cond("priority", "is", ["high", "urgent"]))),
        state(group("or", cond("assignee", "is", ["me"]), group("and", cond("label", "is_empty"))), BOARD_DISPLAY),
        state(group("and", cond("text", "contains", "x" * 200), cond("status", "is", ["${status}"]))),
        state(group("and", cond("due_date", "before", {"relative": "today", "offset_days": 3}),
                    cond("project", "is", ["${project}"])), {**LIST_DISPLAY, "group_by": "project"}),
        state(group("and", cond("created_at", "after", "2026-01-01")),
              {**LIST_DISPLAY, "layout": "board", "sub_issues": "hidden", "properties": []}),
        {"filter": group("and"), "display": {"layout": "list"}},
    ]
    for i, value in enumerate(good_states):
        s.http("POST", V, body={"name": f"S3 View {i}", "visibility": "personal", "state": value},
               capture={f"v{i}": "/id"})
    s.http("POST", V, body={"name": "  S3 Shared  ", "description": "for everyone", "icon": "star-filled_2",
                            "color": "#ABCDEF", "visibility": "workspace", "state": good_states[1]},
           capture={"shared": "/id"})
    s.http("POST", V, MEMBER, body={"name": "S3 member personal", "visibility": "personal", "state": state()},
           capture={"mine": "/id"})
    s.http("POST", V, MEMBER, body={"name": "s3 member shared", "visibility": "workspace", "state": state()},
           capture={"mshared": "/id"})
    s.http("POST", V, ADMIN, body={"name": "S3 admin shared", "visibility": "workspace", "state": state()},
           capture={"ashared": "/id"})

    # invalid states: the path of the first bad node
    bad_states = [
        state(group("and", cond("text", "contains", "x" * 201))),
        state(group("and", cond("priority", "is", ["nope"]))),
        state(group("and", cond("priority", "is", []))),
        state(group("and", cond("priority", "contains", "x"))),
        state(group("and", cond("status", "is", ["not-an-id"]))),
        state(group("and", cond("due_date", "before", {"relative": "today", "offset_days": 100000}))),
        state(group("and", cond("due_date", "before", "2026-02-30"))),
        state(group("and", cond("custom", "is", ["a"]))),
        state(group("and", group("or", group("and", group("or", group("and", cond("priority", "is", ["high"]))))))),
        state(group("and", *[cond("priority", "is", ["high"])] * 60)),
        state(group("and", cond("priority", "is", ["high"] * 200))),
        state(group("and"), {**LIST_DISPLAY, "properties": ["id", "id"]}),
        state(group("and"), {**LIST_DISPLAY, "group_by": "status", "sub_group_by": "status"}),
    ]
    for value in bad_states:
        s.http("POST", V, body={"name": "Bad", "visibility": "personal", "state": value})
    # states serde refuses (400)
    for value in [{"filter": group("and")}, {"filter": group("and"), "display": LIST_DISPLAY, "x": 1},
                  state(group("xor")), state(None, {**LIST_DISPLAY, "layout": "grid"}),
                  state(group("and", {"field": "priority"})), "state", None]:
        s.http("POST", V, body={"name": "Bad", "visibility": "personal", "state": value})

    # other fields
    for body in [{"name": "   "}, {"name": "n" * 81}, {"description": "d" * 501}, {"icon": "a b"}, {"icon": ""},
                 {"icon": "i" * 65}, {"color": "#GGGGGG"}, {"color": "abcdef"}, {"color": "#abc"}]:
        s.http("POST", V, body={"name": "ok", "visibility": "personal", "state": state(), **body})
    for body in [{"name": "x", "state": state()}, {"name": "x", "visibility": "team", "state": state()},
                 {"visibility": "personal", "state": state()}, {"name": "x", "visibility": "personal"},
                 {"name": "x", "visibility": "personal", "state": state(), "extra": 1},
                 {"name": None, "visibility": "personal", "state": state()},
                 {"name": "x", "visibility": "personal", "state": state(), "description": None}]:
        s.http("POST", V, body=body)
    s.http("POST", V, NOBODY, body={"name": "x", "visibility": "personal", "state": state()})
    s.http("POST", V, GUEST, body={"name": "x", "visibility": "personal", "state": state()})
    s.http("POST", V, OUTSIDER, body={"name": "x", "visibility": "personal", "state": state()})

    # reads
    s.http("GET", V)
    s.http("GET", V, MEMBER)
    s.http("GET", V, ADMIN)
    for who, header in EVERYONE:
        s.http("GET", V + "/${mine}", header)
        s.http("GET", V + "/${shared}", header)
    s.http("GET", V + "/bad")
    s.http("GET", V + "/" + MISSING)

    # edits
    S = V + "/${shared}"
    s.http("PATCH", S, body={"name": "x"})
    s.http("PATCH", S, body={"expected_version": "1"})
    s.http("PATCH", S, body={"expected_version": 1, "visibility": "team"})
    s.http("PATCH", S, body={"expected_version": 1, "state": {"filter": group("and")}})
    s.http("PATCH", S, body={"expected_version": 1, "icon": 5})
    s.http("PATCH", S, body={"expected_version": 1, "name": " "})
    s.http("PATCH", S, body={"expected_version": 1, "description": "d" * 501})
    s.http("PATCH", S, body={"expected_version": 1, "icon": "a b"})
    s.http("PATCH", S, body={"expected_version": 1, "color": "#12345"})
    s.http("PATCH", S, body={"expected_version": 1, "state": bad_states[0]})
    s.http("PATCH", S, body={"expected_version": 7, "name": "stale"})
    s.http("PATCH", S, MEMBER, body={"expected_version": 1, "name": "member edit"})
    s.http("PATCH", S, GUEST, body={"expected_version": 1, "name": "guest edit"})
    s.http("PATCH", S, OUTSIDER, body={"expected_version": 1, "name": "outsider edit"})
    s.http("PATCH", S, NOBODY, body={"expected_version": 1, "name": "x"})
    s.http("PATCH", S, ADMIN, body={"expected_version": 1, "name": "S3 Shared by admin", "description": "",
                                    "state": good_states[2]})
    s.http("PATCH", S, ADMIN, body={"expected_version": 2, "visibility": "personal"})
    s.http("PATCH", S, ADMIN, body={"expected_version": 2, "visibility": "workspace", "icon": None})
    s.http("PATCH", S, body={"expected_version": 3, "color": None, "name": "S3 Shared"})
    s.http("PATCH", S, body={"expected_version": 4, "icon": "bolt", "color": "#00FF00", "state": None})
    s.http("PATCH", S, body={"expected_version": 5})
    s.http("PATCH", V + "/${mine}", body={"expected_version": 1, "name": "x"})
    s.http("PATCH", V + "/${mshared}", ADMIN, body={"expected_version": 1, "name": "admin edits member's"})
    s.http("PATCH", V + "/${ashared}", body={"expected_version": 1, "name": "owner edits admin's"})
    s.http("PATCH", V + "/${ashared}", body={"expected_version": 2, "visibility": "personal"})
    s.http("PATCH", V + "/bad", body={"expected_version": 1})

    # favorites
    for view in ["v0", "shared", "v1", "v1", "mshared"]:
        s.http("PUT", V + "/${" + view + "}/favorite")
    s.http("PUT", V + "/${mine}/favorite")
    s.http("PUT", V + "/bad/favorite")
    s.http("PUT", V + "/${shared}/favorite", GUEST)
    s.http("PUT", V + "/${shared}/favorite", NOBODY)
    s.http("PUT", V + "/${shared}/favorite", MEMBER)
    s.http("PUT", V + "/${mshared}/favorite", MEMBER)
    s.http("PUT", V + "/${mine}/favorite", MEMBER)
    s.http("GET", V)
    s.http("GET", V, MEMBER)
    O = WS + "/view-favorites/order"
    for ids in [["${v0}", "${shared}"], ["${v0}", "${v0}", "${shared}", "${v1}"],
                ["${v0}", "${shared}", "${v1}", "${mshared}", "${mine}"], ["bad", "${v0}"], [MISSING],
                ["${v0}"] * 501]:
        s.http("PUT", O, body={"view_ids": ids})
    for body in [{}, {"view_ids": None}, {"view_ids": [1]}, {"view_ids": [], "x": 1}]:
        s.http("PUT", O, body=body)
    s.http("PUT", O, body={"view_ids": ["${v0}", "${shared}", "${v1}", "${mshared}"]})
    s.http("PUT", O, body={"view_ids": ["${mshared}", "${v1}", "${shared}", "${v0}"]})
    s.http("PUT", O, MEMBER, body={"view_ids": ["${mine}", "${shared}", "${mshared}"]})
    s.http("PUT", O, ADMIN, body={"view_ids": []})
    s.http("PUT", O, GUEST, body={"view_ids": []})
    s.http("PUT", O, NOBODY, body={"view_ids": []})
    s.http("GET", V)
    s.http("DELETE", V + "/${v1}/favorite")
    s.http("DELETE", V + "/${v1}/favorite")
    s.http("DELETE", V + "/${mine}/favorite")
    # the shared view turns personal: the member's favorite of it goes
    s.http("PATCH", S, body={"expected_version": 6, "visibility": "personal"})
    s.http("GET", V, MEMBER)
    s.http("PUT", O, MEMBER, body={"view_ids": ["${mine}", "${mshared}"]})
    s.http("GET", V)

    # deletes
    s.http("DELETE", V + "/${mshared}", OUTSIDER)
    s.http("DELETE", V + "/${ashared}", MEMBER)
    s.http("DELETE", V + "/${mshared}", NOBODY)
    s.http("DELETE", V + "/bad")
    s.http("DELETE", V + "/${mshared}", ADMIN)
    s.http("DELETE", V + "/${mshared}", ADMIN)
    s.http("DELETE", V + "/${mine}")
    s.http("DELETE", V + "/${v0}")
    s.http("GET", V)
    s.http("GET", V, MEMBER)

    # per-page preferences
    PR = WS + "/view-preferences/"
    for key in ["all", "preset:mine", "project:${project}"]:
        s.http("GET", PR + key)
    for key in ["mine", "preset:nope", "project:bad", "project:", "x:y", "all:x", "preset:", "ALL"]:
        s.http("GET", PR + key)
        s.http("PUT", PR + key, body={"state": state()})
    for key in ["all", "preset:mine", "preset:overdue", "preset:due_soon", "preset:current_week", "preset:my_week",
                "project:${project}"]:
        s.http("PUT", PR + key, body={"state": good_states[2]})
    s.http("PUT", PR + "project:" + MISSING, body={"state": state()})
    s.http("PUT", PR + "all", body={"state": good_states[4]})
    s.http("PUT", PR + "all", body={"state": bad_states[1]})
    s.http("PUT", PR + "all", body={"state": {"filter": group("and")}})
    s.http("PUT", PR + "all", body={})
    s.http("PUT", PR + "all", body={"state": state(), "x": 1})
    for key in ["all", "preset:my_week", "project:${project}"]:
        s.http("GET", PR + key)
    s.every_caller("GET", PR + "all")
    s.every_caller("PUT", PR + "preset:mine", body={"state": good_states[1]})
    s.http("GET", PR + "preset:mine", MEMBER)
    s.http("GET", FOREIGN_WS + "/view-preferences/all")

    # project order
    s.http("POST", WS + "/projects", body={"name": "S3 Order A", "key": "S3ORDA", "color": "#111111"},
           capture={"pa": "/id"})
    s.http("POST", WS + "/projects", body={"name": "S3 Order Secret", "key": "S3ORDS", "color": "#222222",
                                           "private": True}, capture={"ps": "/id"})
    PO = WS + "/project-order"
    s.every_caller("GET", PO)
    for ids in [["${pa}", "${project}", "${ps}"], ["${pa}", "${pa}"], ["bad"], [MISSING], ["${pa}"] * 501]:
        s.http("PUT", PO, body={"project_ids": ids})
    for body in [{}, {"project_ids": None}, {"project_ids": "x"}, {"project_ids": [], "x": 1}]:
        s.http("PUT", PO, body=body)
    s.http("PUT", PO, MEMBER, body={"project_ids": ["${ps}"]})
    s.http("PUT", PO, MEMBER, body={"project_ids": ["${project}", "${pa}"]})
    s.http("PUT", PO, GUEST, body={"project_ids": []})
    s.http("PUT", PO, OUTSIDER, body={"project_ids": []})
    s.http("PUT", PO, NOBODY, body={"project_ids": []})
    s.http("GET", PO)
    s.http("GET", PO, MEMBER)
    s.http("PUT", PO, body={"project_ids": ["${ps}"]})
    s.http("GET", PO)
    s.http("DELETE", WS + "/projects/${ps}?expected_version=0")
    s.http("GET", PO)
    s.http("PUT", PO, body={"project_ids": ["${ps}"]})
    s.http("PUT", PO, body={"project_ids": []})
    s.http("GET", PO)
    s.write()


if __name__ == "__main__":
    comments_notifications()
    time_entries()
    views()
