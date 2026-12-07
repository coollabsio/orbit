#!/usr/bin/env python3
"""Writes the d8b-webhooks*.json scenarios (outgoing webhooks, D8b) into DIR (default: this folder).

d8b-webhooks.json: every /webhooks route with valid and error inputs, the roles, and task events. Their deliveries
go to the receiver's /ok and /fail paths; each list of deliveries comes after a wait, so it sees every first attempt
done, and the scenario ends before the first retry (10 s), so no job runs while the harness stops the servers.
Replay both with --frame-wait 1.5s (each wait is two frame waits: A's, then B's).
d8b-webhooks-delivery.json: task events delivered to the receiver's /ok, /fail, /gone and /redirect paths and to
a closed port; the receiver (d8b-webhooks-receiver) records and checks what both servers send.

Base: d8b-webhooks-prep.sh. The receiver must listen on 127.0.0.1:24225.
"""
import json
import os
import sys

RECEIVER = "http://127.0.0.1:24225"
WS = "/api/v1/workspaces/${ws}"
T1_BEFORE_MOVE = 2  # created 0, edited 1, auto-closed 2
T2_TRASHED = 2
NEW_ID = "01a23dc1-0000-7000-8000-0000000d8bff"  # a v7 id that nothing has


def step(method, path, tok="owner", body=None, capture=None, header=None, text=None, name=None, base=WS):
    s = {"kind": "http", "method": method, "path": base + path, "header": {}}
    if tok:
        s["header"]["authorization"] = "Bearer ${tok_%s}" % tok
    if header:
        s["header"].update(header)
    if body is not None:
        s["json"] = body
    if text is not None:
        s["text"] = text
    if capture:
        s["capture"] = capture
    if name:
        s["name"] = name
    return s


def project(key, var):
    return [
        step("POST", "/projects", body={"name": "WH " + key, "key": key, "color": "#123456"},
             capture={var: "/id"}),
        step("GET", "/projects/${%s}/statuses" % var, capture={var + "_s": "/items/0/id", var + "_done": "/items/3/id"}),
    ]


def hook(name, url, events, projects, var, tok="owner", **extra):
    body = {"name": name, "url": url, "event_types": events, "project_ids": projects}
    body.update(extra)
    return step("POST", "/webhooks", tok=tok, body=body, capture={var: "/id", var + "_secret": "/signing_secret"})


ALL = ["task.created", "task.updated", "task.deleted"]


# wait lets the deliveries of earlier steps finish: the workspace events socket sends its first frame, then
# nothing until --frame-wait ends.
def wait(conn):
    return [
        {"kind": "ws_open", "conn": conn, "path": WS + "/events", "header": {"authorization": "Bearer ${tok_owner}"}},
        {"kind": "ws_recv", "conn": conn},
        {"kind": "ws_recv", "conn": conn},
        {"kind": "ws_close", "conn": conn},
    ]


def valid(**change):
    body = {"name": "Valid", "url": RECEIVER + "/ok/valid", "event_types": ["task.created"],
            "project_ids": ["${pa}"]}
    for key, value in change.items():
        if value is ...:
            body.pop(key)
        else:
            body[key] = value
    return body


def routes():
    steps = []
    steps += project("WHA", "pa") + project("WHB", "pb") + project("WHT", "pt")
    steps.append(step("DELETE", "/projects/${pt}?expected_version=0"))
    # Who may call, in the order Rust checks: session, workspace id, membership, permission, then the body.
    steps += [
        step("GET", "/webhooks", tok=None, name="no session"),
        step("POST", "/webhooks", tok=None, text="{", header={"content-type": "application/json"},
             name="no session before the body"),
        step("GET", "/webhooks", tok=None, header={"authorization": "Bearer nope"}, name="unknown session"),
        step("GET", "/api/v1/workspaces/nope/webhooks", base="", name="bad workspace id"),
        step("GET", "/api/v1/workspaces/${other_ws}/webhooks", base="", name="not a member"),
        step("GET", "/api/v1/workspaces/%s/webhooks" % NEW_ID, base="", name="unknown workspace"),
        step("GET", "/webhooks", tok="outsider", name="outsider"),
        step("GET", "/webhooks", tok="member", name="member"),
        step("POST", "/webhooks", tok="member", text="{", header={"content-type": "application/json"},
             name="member, bad body"),
        step("GET", "/webhooks", tok="admin", name="admin"),
        step("GET", "/webhooks", name="owner, none yet"),
    ]
    # Bodies that do not decode: 400.
    steps += [
        step("POST", "/webhooks", text="{}", header={"content-type": "text/plain"}, name="not JSON"),
        step("POST", "/webhooks", text="[]", header={"content-type": "application/json"}, name="an array"),
        step("POST", "/webhooks", text="null", header={"content-type": "application/json"}, name="null"),
        step("POST", "/webhooks", body=valid(project_ids=...), name="missing project_ids"),
        step("POST", "/webhooks", body=valid(name=...), name="missing name"),
        step("POST", "/webhooks", body=valid(extra=1), name="unknown field"),
        step("POST", "/webhooks", body=valid(event_types=["task.purged"]), name="unknown event type"),
        step("POST", "/webhooks", body=valid(event_types=["TASK.CREATED"]), name="event type case"),
        step("POST", "/webhooks", body=valid(event_types=None), name="null event types"),
        step("POST", "/webhooks", body=valid(event_types=[None]), name="null event type"),
        step("POST", "/webhooks", body=valid(project_ids=[None]), name="null project id"),
        step("POST", "/webhooks", body=valid(project_ids=[1]), name="number project id"),
        step("POST", "/webhooks", body=valid(project_ids="${pa}"), name="project ids not a list"),
        step("POST", "/webhooks", body=valid(enabled=None), name="null enabled"),
        step("POST", "/webhooks", body=valid(enabled="yes"), name="text enabled"),
        step("POST", "/webhooks", body=valid(name=None), name="null name"),
        step("POST", "/webhooks", body=valid(url=7), name="number url"),
    ]
    # Fields that decode but are not valid: 422 with the field.
    for field, value, name in [
        ("name", "  ", "blank name"),
        ("name", "", "empty name"),
        ("name", "n" * 101, "name of 101"),
        ("name", "é" * 101, "name of 101 chars"),
        ("url", "not a url", "url not a URL"),
        ("url", "", "empty url"),
        ("url", "ftp://hooks.example.com/x", "ftp url"),
        ("url", "https://", "url without host"),
        ("url", "mailto:a@example.com", "mailto url"),
        ("url", "https://hooks.example.com/" + "a" * 2030, "url of 2056"),
        ("event_types", [], "no event types"),
        ("project_ids", [], "no projects"),
        ("project_ids", ["nope"], "bad project id"),
        ("project_ids", [NEW_ID.upper()], "upper case project id"),
        ("project_ids", [NEW_ID], "unknown project"),
        ("project_ids", ["${other_project}"], "project of another workspace"),
        ("project_ids", ["${pt}"], "trashed project"),
        ("project_ids", ["${pa}", NEW_ID], "one unknown project"),
        ("project_ids", ["01a23dc1-0000-7000-8000-%012x" % i for i in range(201)], "201 projects"),
    ]:
        steps.append(step("POST", "/webhooks", body=valid(**{field: value}), name=name))
    steps.append(step("POST", "/webhooks", body=valid(name="  ", url="ftp://x", event_types=[], project_ids=[]),
                      name="several invalid: name first"))
    steps.append(step("POST", "/webhooks", body=valid(url="ftp://x", event_types=[], project_ids=["nope"]),
                      name="several invalid: url next"))
    # Valid subscriptions. Event types and projects are stored sorted, without duplicates; names and URLs trimmed.
    steps += [
        hook(" Alpha hook ", RECEIVER + "/fail/w1",
             ["task.updated", "task.created", "task.deleted", "task.created"], ["${pa}", "${pa}"], "w1"),
        hook("Beta hook", RECEIVER + "/ok/w2", ["task.updated"], ["${pb}"], "w2"),
        hook("Off hook", RECEIVER + "/ok/w3", ALL, ["${pb}", "${pa}"], "w3", enabled=False),
        hook("n" * 100, "  http://localhost:24225/ok/w4?x=1#frag  ", ["task.deleted"], ["${pa}"], "w4",
             tok="admin", enabled=True),
        hook("é" * 100, RECEIVER + "/ok/w5", ["task.created"], ["${pb}"], "w5"),
        step("GET", "/webhooks", name="four"),
        step("GET", "/webhooks", tok="admin", name="admin list"),
        step("GET", "/webhooks/${w1}"),
        step("GET", "/webhooks/nope"),
        step("GET", "/webhooks/" + NEW_ID),
        step("GET", "/webhooks/" + NEW_ID + "/deliveries"),
        step("GET", "/api/v1/workspaces/${other_ws}/webhooks/${w1}", tok="outsider", base="",
             name="webhook of another workspace"),
        step("GET", "/webhooks/${w1}", tok="member"),
    ]
    # Updates: omitted and null fields keep their value.
    steps += [
        step("PATCH", "/webhooks/${w5}", body={}, name="empty patch"),
        step("PATCH", "/webhooks/${w5}", body={"name": None, "url": None, "event_types": None,
                                               "project_ids": None, "enabled": None}, name="null patch"),
        step("PATCH", "/webhooks/${w5}", body={"name": " Renamed ", "url": RECEIVER + "/ok/w5b"}),
        step("PATCH", "/webhooks/${w5}", body={"event_types": ["task.deleted", "task.updated"],
                                               "project_ids": ["${pb}", "${pa}"]}),
        step("PATCH", "/webhooks/${w5}", body={"url": "gopher://x"}),
        step("PATCH", "/webhooks/${w5}", body={"event_types": []}),
        step("PATCH", "/webhooks/${w5}", body={"project_ids": []}),
        step("PATCH", "/webhooks/${w5}", body={"project_ids": ["${pt}"]}),
        step("PATCH", "/webhooks/${w5}", body={"name": ""}),
        step("PATCH", "/webhooks/${w5}", body={"enabled": "no"}),
        step("PATCH", "/webhooks/${w5}", body={"color": "red"}),
        step("PATCH", "/webhooks/${w5}", text="{}", header={"content-type": "text/plain"}),
        step("PATCH", "/webhooks/nope", body={"name": "x"}),
        step("PATCH", "/webhooks/nope", text="{", header={"content-type": "application/json"},
             name="bad body before the webhook"),
        step("PATCH", "/webhooks/" + NEW_ID, body={}),
        step("PATCH", "/webhooks/${w5}", tok="member", body={"name": "x"}),
        step("GET", "/webhooks/${w5}"),
    ]
    # Task events. w1's deliveries fail (500) and wait for a retry; the others are delivered.
    steps += [
        step("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${pa_s}", "title": "WH one"},
             capture={"t1": "/id", "t1v": "/version"}),
        step("PATCH", "/tasks/${t1}", body={"expected_version": 0, "priority": "high",
                                             "title": "WH one!"}, capture={"t1v": "/version"}),
        step("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${pa_s}", "title": "WH two",
                                     "parent_task_id": "${t1}"}, capture={"t2": "/id", "t2v": "/version"}),
        step("PATCH", "/tasks/${t2}", body={"expected_version": 0, "status_id": "${pa_done}"},
             capture={"t2v": "/version"}, name="closing the only child auto-closes the parent"),
        step("GET", "/tasks/${t1}", capture={"t1v": "/version"}),
        step("PATCH", "/tasks/${t1}", body={"expected_version": T1_BEFORE_MOVE, "project_id": "${pb}",
                                             "status_id": "${pb_s}"}, capture={"t1v": "/version"},
             name="move to another project"),
        step("DELETE", "/tasks/${t2}?expected_version=1"),
        step("GET", "/tasks/trash/${t2}", capture={"t2v": "/version"}),
        step("POST", "/tasks/${t2}/restore", body={"expected_version": T2_TRASHED}, capture={"t2v": "/version"}),
        step("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${pa_s}", "title": "WH three"},
             capture={"t3": "/id", "t3v": "/version"}),
        step("PATCH", "/tasks/${t3}", body={"expected_version": 0, "duplicate_of_id": "${t2}"},
             capture={"t3v": "/version"}, name="mark duplicate"),
        step("POST", "/tasks/bulk", body={"updates": [{"id": "${t3}", "expected_version": 1,
                                                       "priority": "low"}]}, name="bulk"),
    ]
    # Deliveries: listed newest first, retried only when failed or cancelled.
    steps += wait("wait1")
    steps += [
        step("GET", "/webhooks/${w1}/deliveries", capture={"d1": "/0/id"}),
        step("GET", "/webhooks/${w2}/deliveries", capture={"d2": "/0/id"}),
        step("GET", "/webhooks/${w3}/deliveries", name="disabled: none"),
        step("GET", "/webhooks/${w4}/deliveries"),
        step("GET", "/webhooks/${w5}/deliveries"),
        step("POST", "/webhooks/${w1}/deliveries/${d1}/retry", name="pending: not retryable"),
        step("POST", "/webhooks/${w2}/deliveries/${d2}/retry", name="succeeded: not retryable"),
        step("POST", "/webhooks/${w1}/deliveries/nope/retry"),
        step("POST", "/webhooks/${w1}/deliveries/%s/retry" % NEW_ID),
        step("POST", "/webhooks/${w2}/deliveries/${d1}/retry", name="delivery of another webhook"),
        step("POST", "/webhooks/nope/deliveries/${d1}/retry"),
        step("POST", "/webhooks/${w1}/deliveries/${d1}/retry", tok="member"),
        step("PATCH", "/webhooks/${w1}", body={"enabled": False}, name="turning it off cancels"),
        step("GET", "/webhooks/${w1}/deliveries"),
        step("POST", "/webhooks/${w1}/deliveries/${d1}/retry", name="cancelled: retried"),
        step("PATCH", "/webhooks/${w2}", body={"project_ids": ["${pa}"]}, name="its project left"),
        step("GET", "/webhooks/${w2}/deliveries"),
    ]
    # Secrets and deletes. Only w3, which has no deliveries, gets a new secret: the receiver checks the signature
    # of a delivery with the secret it finds in the database.
    steps += [
        step("POST", "/webhooks/${w3}/rotate-secret", capture={"w3_secret2": "/signing_secret"}),
        step("POST", "/webhooks/nope/rotate-secret"),
        step("POST", "/webhooks/%s/rotate-secret" % NEW_ID),
        step("POST", "/webhooks/${w1}/rotate-secret", tok="member"),
        step("POST", "/webhooks/${w1}/rotate-secret", tok=None),
        step("DELETE", "/webhooks/${w2}", tok="member"),
        step("DELETE", "/webhooks/${w2}", tok="admin"),
        step("DELETE", "/webhooks/${w2}"),
        step("GET", "/webhooks/${w2}/deliveries"),
        step("DELETE", "/webhooks/nope"),
        step("PATCH", "/webhooks/${w3}", body={"enabled": True, "project_ids": ["${pb}"]}),
        step("GET", "/webhooks", name="final list"),
    ]
    # The retried delivery ran once more: its subscription is off, so it is cancelled again without a send.
    steps += wait("wait2")
    steps += [step("GET", "/webhooks/${w1}/deliveries"), step("GET", "/webhooks/${w4}/deliveries")]
    return steps


def deliveries():
    steps = []
    steps += project("WHC", "pc") + project("WHD", "pd")
    steps += [
        hook("All", RECEIVER + "/ok/all", ALL, ["${pc}"], "h_all"),
        hook("Updates", RECEIVER + "/ok/updates", ["task.updated"], ["${pd}"], "h_upd"),
        hook("Both", RECEIVER + "/ok/both", ALL, ["${pc}", "${pd}"], "h_both"),
        hook("Fails", RECEIVER + "/fail/created", ["task.created"], ["${pc}"], "h_fail"),
        hook("Gone", RECEIVER + "/gone/deleted", ["task.deleted"], ["${pc}"], "h_gone"),
        hook("Redirect", RECEIVER + "/redirect/created", ["task.created"], ["${pd}"], "h_redirect"),
        hook("Closed", "http://127.0.0.1:24229/closed", ["task.created"], ["${pd}"], "h_closed"),
        step("POST", "/tasks", body={"project_id": "${pc}", "status_id": "${pc_s}", "title": "D one",
                                     "description": "Line <b>&amp; \"quoted\" ☃"},
             capture={"t1": "/id", "t1v": "/version"}),
        step("PATCH", "/tasks/${t1}", body={"expected_version": 0, "title": "D one!", "estimate": 3},
             capture={"t1v": "/version"}),
        step("POST", "/tasks", body={"project_id": "${pd}", "status_id": "${pd_s}", "title": "D two",
                                     "parent_task_id": "${t1}"}, capture={"t2": "/id", "t2v": "/version"}),
        step("PATCH", "/tasks/${t2}", body={"expected_version": 0, "priority": "urgent"},
             capture={"t2v": "/version"}, name="parent shown only to Both"),
        step("PATCH", "/tasks/${t1}", body={"expected_version": 1, "project_id": "${pd}",
                                             "status_id": "${pd_s}"}, capture={"t1v": "/version"},
             name="move: All gets moved_out, Updates the move without from"),
        step("DELETE", "/tasks/${t1}?expected_version=2"),
        step("POST", "/tasks", body={"project_id": "${pc}", "status_id": "${pc_s}", "title": "D three"},
             capture={"t3": "/id", "t3v": "/version"}),
        step("DELETE", "/tasks/${t3}?expected_version=0"),
    ]
    steps += wait("wait")
    for var in ["h_all", "h_upd", "h_both", "h_fail", "h_gone", "h_redirect", "h_closed"]:
        steps.append(step("GET", "/webhooks/${%s}/deliveries" % var))
    return steps


def write(directory, name, description, steps):
    scenario = {"version": 1, "name": name, "description": description, "origin": "http://127.0.0.1:8888",
                "vars": {}, "steps": steps}
    with open(os.path.join(directory, name + ".json"), "w") as out:
        json.dump(scenario, out, indent=1, ensure_ascii=False)
        out.write("\n")


if __name__ == "__main__":
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    write(directory, "d8b-webhooks", "Hand-written: every /webhooks route, errors, roles, task events", routes())
    write(directory, "d8b-webhooks-delivery", "Hand-written: deliveries to a local receiver", deliveries())
