#!/usr/bin/env python3
"""Writes d3-recurrence.json: recurring tasks through PATCH /tasks/{id} (set, replace, stop, every frequency and
base, weekdays, invalid rules) and the next occurrence that completing a repeating task creates.

Base: d3-prep.sh (sqlite or pg), then the time zones below on the copy the replay uses:

    UPDATE users SET timezone = 'Europe/Budapest' WHERE email = 'member@example.com';
    UPDATE users SET timezone = 'america/NEW_YORK' WHERE email = 'test@example.com';

The harness masks times between the run start and 400 days later, so the due dates here lie in 2028 to 2030: the
next due date of a rule on a fixed calendar then follows from the previous due date alone and is compared as is.

    python3 d3-recurrence.py > d3-recurrence.json
"""
import json

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
WS = "/api/v1/workspaces/${ws}"
TASKS = WS + "/tasks"
ADMIN_ID = "01a23dc1-0000-7000-8000-00000000d3a1"  # d3-prep.sh's admin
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


def create(name, title, header=OWNER, **extra):
    body = {"project_id": "${project}", "status_id": "${s_todo}", "title": title, **extra}
    http("POST", TASKS, header=header, body=body, capture={name: "/id"})
    versions[name] = 0


def patch(name, header=OWNER, bump=True, **changes):
    """PATCHes task ${name} at its counted version; bump=False for a request that fails."""
    http("PATCH", TASKS + "/${%s}" % name, header=header, body={"expected_version": versions[name], **changes})
    if bump:
        versions[name] += 1


def raw_patch(name, recurrence_json, bump=False):
    """A PATCH whose recurrence is raw JSON text (forms a dict cannot hold)."""
    http("PATCH", TASKS + "/${%s}" % name, text='{"expected_version":%d,"recurrence":%s}' % (versions[name], recurrence_json))
    if bump:
        versions[name] += 1


def rule(frequency, interval=1, base="due", weekdays=None):
    value = {"frequency": frequency, "interval": interval, "base": base}
    if weekdays is not None:
        value["weekdays"] = weekdays
    return value


def occurrences(title, capture=None):
    """The occurrences of a series, newest first (the list shows completed tasks too)."""
    http("GET", TASKS + "?project_id=${project}&search=" + title.replace(" ", "%20") + "&sort=created_at&order=desc",
         capture=capture)


def main():
    http("POST", WS + "/projects", body={"name": "RC Recurrence", "key": "RCR", "color": "#335577"},
         capture={"project": "/id"})
    names = ["backlog", "todo", "progress", "done", "cancelled", "duplicate"]
    http("GET", WS + "/projects/${project}/statuses", capture={"s_" + n: "/items/%d/id" % i for i, n in enumerate(names)})
    http("POST", WS + "/projects/${project}/cycles",
         body={"name": "RC One", "starts_at": "2030-01-01T00:00:00.000Z", "ends_at": "2030-03-01T00:00:00.000Z"},
         capture={"cycle": "/id"})

    # Set a rule: every frequency, weekdays, both bases; a range keeps its length.
    create("daily", "RC Daily", due_at="2030-01-31T09:00:00.000Z", assignee_ids=[ADMIN_ID], priority="high")
    patch("daily", recurrence=rule("daily"), cycle_id="${cycle}")
    create("weekly", "RC Weekly", due_start_at="2030-01-28T14:00:00.000Z", due_at="2030-01-30T14:00:00.000Z")
    patch("weekly", recurrence=rule("weekly", 2, weekdays=["wed", "mon"]))
    create("monthly", "RC Monthly", due_at="2030-01-31T23:30:00.000Z")
    patch("monthly", recurrence=rule("monthly"))
    create("yearly", "RC Yearly", due_at="2028-02-29T12:00:00.000Z")
    patch("yearly", recurrence=rule("yearly"))
    create("after", "RC After done", due_at="2030-01-10T08:00:00.000Z")
    patch("after", recurrence=rule("weekly", 3, base="completion"))
    create("undated", "RC Undated")
    patch("undated", recurrence=rule("daily", 2))
    http("GET", TASKS + "/${weekly}")

    # Replace a rule (the anchor moves with the due date), and the forms serde also reads.
    patch("monthly", recurrence=rule("monthly", 2), due_at="2030-01-31T22:30:00.000Z")
    raw_patch("monthly", '["monthly",1,[],"due"]', bump=True)
    raw_patch("monthly", '{"frequency":{"monthly":null},"interval":1,"base":"due"}', bump=True)

    # Invalid rules: 422 for a rule out of range, 400 for one that does not decode.
    for bad in [rule("daily", 0), rule("daily", 366), rule("daily", weekdays=["mon"]),
                rule("weekly", base="completion", weekdays=["fri"]), rule("monthly", weekdays=["sun"])]:
        patch("daily", bump=False, recurrence=bad)
    for bad in [{"frequency": "daily", "interval": 1}, {"interval": 1, "base": "due"},
                {"frequency": "hourly", "interval": 1, "base": "due"}, {"frequency": "Daily", "interval": 1, "base": "due"},
                {"frequency": "daily", "interval": 70000, "base": "due"}, {"frequency": "daily", "interval": -1, "base": "due"},
                {"frequency": "daily", "interval": "1", "base": "due"}, {"frequency": "daily", "interval": 1.5, "base": "due"},
                {"frequency": "daily", "interval": 1, "base": "due", "weekdays": None},
                {"frequency": "weekly", "interval": 1, "base": "due", "weekdays": ["monday"]},
                {"frequency": "daily", "interval": 1, "base": "due", "until": "2031-01-01"},
                {"frequency": None, "interval": 1, "base": "due"}, "daily", 1]:
        patch("daily", bump=False, recurrence=bad)
    raw_patch("daily", '{"frequency":"daily","interval":1,"base":"due","base":"completion"}')
    raw_patch("daily", '{"frequency":"daily","interval":1.0,"base":"due"}')
    raw_patch("daily", '["daily",1,"due"]')
    raw_patch("daily", '{"frequency":{"daily":1},"interval":1,"base":"due"}')
    # No session; a malformed rule without a session (the body is read first); not the task's member.
    http("PATCH", TASKS + "/${daily}", header={}, body={"expected_version": versions["daily"], "recurrence": rule("daily")})
    http("PATCH", TASKS + "/${daily}", header={}, body={"expected_version": versions["daily"], "recurrence": rule("daily", 0)})
    http("PATCH", TASKS + "/${daily}", header={}, body={"expected_version": versions["daily"], "recurrence": {"x": 1}})
    patch("daily", header=GUEST, bump=False, recurrence=rule("daily", 2))
    patch("daily", header=OUTSIDER, bump=False, recurrence=rule("daily", 2))

    # Complete each series: the next occurrence is open, keeps the details, and has the next due date.
    for name, title in [("daily", "RC Daily"), ("weekly", "RC Weekly"), ("monthly", "RC Monthly"),
                        ("yearly", "RC Yearly"), ("after", "RC After done"), ("undated", "RC Undated")]:
        patch(name, status_id="${s_done}")
        occurrences(title, capture={name + "_next": "/items/0/id"} if name in ("daily", "weekly") else None)
    http("GET", TASKS + "/${daily_next}")
    http("GET", TASKS + "/${daily_next}/activity")
    http("GET", WS + "/notifications", header={"authorization": "Bearer ${tok_admin}"})

    # Cancelled repeats too; reopening and closing again never makes a second successor.
    versions["weekly_next"] = 0
    patch("weekly_next", status_id="${s_cancelled}")
    occurrences("RC Weekly")
    patch("daily", status_id="${s_todo}")
    patch("daily", status_id="${s_done}")
    occurrences("RC Daily")

    # The member's rule runs in the member's time zone (Europe/Budapest): 09:00 local across the March change.
    create("local", "RC Local", header=MEMBER, due_at="2030-03-30T08:00:00.000Z")
    patch("local", header=MEMBER, recurrence=rule("daily"))
    patch("local", header=MEMBER, status_id="${s_done}")
    occurrences("RC Local")
    # The owner's zone is spelled in another case (jiff ignores ASCII case): 09:00 in New York.
    create("owner_local", "RC Owner zone", due_at="2030-03-09T14:00:00.000Z")
    patch("owner_local", recurrence=rule("daily"))
    patch("owner_local", status_id="${s_done}")
    occurrences("RC Owner zone")

    # Stop repeating: the whole series stops, and the next completion creates nothing.
    versions["daily_next"] = 0
    patch("daily_next", recurrence=None)
    http("GET", TASKS + "/${daily}")
    patch("daily_next", recurrence=None)
    patch("daily_next", status_id="${s_done}")
    occurrences("RC Daily")

    print(json.dumps({"version": 1, "name": "d3-recurrence", "origin": "http://127.0.0.1:8888", "vars": {},
                      "steps": steps}, indent=1))


main()
