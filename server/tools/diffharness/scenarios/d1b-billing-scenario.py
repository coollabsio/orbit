#!/usr/bin/env python3
"""Writes d1b-billing.json: Orbit Cloud billing routes, the read-only guard, trial limits and the Stripe webhook.

Base and replay: see d1b-billing-prep.sh.  Usage: d1b-billing-scenario.py [DIR]
"""
import json
import os
import sys

ORIGIN = "http://127.0.0.1:8888"
steps = []
# A browser request without a session: the origin check passes, so the handler answers.
BROWSER = {"origin": "${origin}"}


def http(name, method, path, token=None, body=None, text=None, header=None, capture=None):
    step = {"kind": "http", "name": name, "method": method, "path": path}
    headers = dict(header or {})
    if token:
        headers["authorization"] = "Bearer ${tok_%s}" % token
    if headers:
        step["header"] = headers
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
    if capture:
        step["capture"] = capture
    steps.append(step)


# GET /api/v1/billing/trial
http("trial without session", "GET", "/api/v1/billing/trial")
http("trial of an account with one", "GET", "/api/v1/billing/trial", "bown")
http("trial of its mailbox (used_trials)", "GET", "/api/v1/billing/trial", "bmem")
http("no trial yet", "GET", "/api/v1/billing/trial", "bout")

# GET /api/v1/workspaces/{id}/billing
for ws in ("wt", "wr", "wp"):
    http(f"billing of {ws} by owner", "GET", "/api/v1/workspaces/${%s}/billing" % ws, "bown")
    http(f"billing of {ws} by member", "GET", "/api/v1/workspaces/${%s}/billing" % ws, "bmem")
    http(f"billing of {ws} by guest", "GET", "/api/v1/workspaces/${%s}/billing" % ws, "bgst")
    http(f"billing of {ws} by outsider", "GET", "/api/v1/workspaces/${%s}/billing" % ws, "bout")
http("billing of the exempt dev workspace", "GET", "/api/v1/workspaces/${dev_ws}/billing", "dev")
http("billing without session", "GET", "/api/v1/workspaces/${wt}/billing")
http("billing of a bad id", "GET", "/api/v1/workspaces/not-a-workspace/billing", "bown")
http("billing of an unknown workspace", "GET", "/api/v1/workspaces/01a23dc1-0000-7000-8000-000000d1bfff/billing", "bown")
http("billing of an encoded id", "GET", "/api/v1/workspaces/%30${wt}/billing", "bown")
http("billing by POST", "POST", "/api/v1/workspaces/${wt}/billing", "bown", body={})

# POST checkout
co = "/api/v1/workspaces/${%s}/billing/checkout"
http("checkout with a bad body and no session", "POST", co % "wt", body={"plan": "team", "extra": 1}, header=BROWSER)
http("checkout without a body", "POST", co % "wt", "bown")
http("checkout without session", "POST", co % "wt", body={"plan": "team"}, header=BROWSER)
http("checkout by a member", "POST", co % "wt", "bmem", body={"plan": "team"})
http("checkout by a guest", "POST", co % "wt", "bgst", body={"plan": "team"})
http("checkout by an outsider", "POST", co % "wt", "bout", body={"plan": "team"})
http("checkout of an unknown plan", "POST", co % "wt", "bown", body={"plan": "gold"})
http("checkout of a paid workspace", "POST", co % "wp", "bown", body={"plan": "team"})
http("checkout of the exempt workspace", "POST", co % "dev_ws", "dev", body={"plan": "team"})
http("checkout without a customer (Stripe down)", "POST", co % "wt", "bown", body={"plan": "team"})
http("checkout with a customer (Stripe down)", "POST", co % "wr", "bown", body={"plan": "team-yearly"})
http("checkout of a bad id", "POST", "/api/v1/workspaces/nope/billing/checkout", "bown", body={"plan": "team"})

# POST portal
po = "/api/v1/workspaces/${%s}/billing/portal"
http("portal without session", "POST", po % "wr", header=BROWSER)
http("portal by a member", "POST", po % "wr", "bmem")
http("portal by an outsider", "POST", po % "wr", "bout")
http("portal without a customer", "POST", po % "wt", "bown")
http("portal of a read-only workspace (Stripe down)", "POST", po % "wr", "bown")
http("portal of a paid workspace (Stripe down)", "POST", po % "wp", "bown")

# The guard on a read-only workspace.
wr = "/api/v1/workspaces/${wr}"
http("read-only: member creates a project", "POST", wr + "/projects", "bmem",
     body={"name": "Blocked", "key": "BLK", "color": "#123ABC", "private": False})
http("read-only: owner renames", "PATCH", wr, "bown", body={"name": "Renamed", "expected_version": 0})
http("read-only: guest writes in chat", "POST", wr + "/chat/conversations", "bgst", body={})
http("read-only: owner invites", "POST", wr + "/invitations", "bown",
     body={"email": "guest1b@example.com", "role": "guest", "delivery": "manual"})
http("read-only: unknown write path", "POST", wr + "/nothing/here", "bmem", body={})
http("read-only: outsider writes (handler answers)", "POST", wr + "/projects", "bout",
     body={"name": "X", "key": "XX", "color": "#123ABC", "private": False})
http("read-only: anonymous writes (handler answers)", "POST", wr + "/projects", header=BROWSER,
     body={"name": "X", "key": "XX", "color": "#123ABC", "private": False})
http("read-only: reads pass", "GET", wr + "/projects", "bmem")
http("read-only: tasks query passes", "POST", wr + "/tasks/query", "bmem", body={})
http("read-only: revoking an invitation passes", "DELETE", wr + "/invitations/01a23dc1-0000-7000-8000-000000d1beee", "bown")
http("read-only: view preferences pass", "PUT", wr + "/view-preferences/tasks", "bmem", body={})
http("read-only: trailing slash", "POST", wr + "/projects/", "bmem", body={})
http("read-only: encoded workspace id", "POST", "/api/v1/workspaces/%30${wr}/projects", "bmem", body={})

# The trial: members are limited by the guard, tasks by the repositories (ORBIT_TRIAL_TASKS=0).
wt = "/api/v1/workspaces/${wt}"
http("trial: member invitation at the limit", "POST", wt + "/invitations", "bown",
     body={"email": "seat1b@example.com", "role": "member", "delivery": "manual"})
http("trial: guest invitation passes the limit", "POST", wt + "/invitations", "bown",
     body={"email": "guest1b@example.com", "role": "guest", "delivery": "manual"})
http("trial: unreadable invitation body", "POST", wt + "/invitations", "bown", text="{not json",
     header={"content-type": "application/json"})
http("trial: outsider invitation (handler answers)", "POST", wt + "/invitations", "bout",
     body={"email": "seat1b@example.com", "role": "member", "delivery": "manual"})
http("trial: project create passes", "POST", wt + "/projects", "bown",
     body={"name": "Trial project", "key": "TRI", "color": "#123ABC", "private": False}, capture={"tp": "/id"})
http("trial: statuses of the project", "GET", wt + "/projects/${tp}/statuses", "bown", capture={"ts": "/items/0/id"})
http("trial: task over the limit", "POST", wt + "/tasks", "bown",
     body={"project_id": "${tp}", "status_id": "${ts}", "title": "One too many"})
http("paid: member creates a project", "POST", "/api/v1/workspaces/${wp}/projects", "bmem",
     body={"name": "Paid project", "key": "PAI", "color": "#123ABC", "private": False})

# The Stripe webhook. ${sig_NAME} and ${stale_NAME} are signed by d1b-billing-prep.sh sign.
WT, WR = "01a23dc1-0000-7000-8000-000000d1b0f1", "01a23dc1-0000-7000-8000-000000d1b0f2"
wh = "/api/v1/billing/stripe/webhook"


def event(name, text, signature):
    http(name, "POST", wh, text=text, header={"content-type": "application/json", "stripe-signature": signature})


def body(**fields):
    return json.dumps(fields, separators=(",", ":"))


updated = body(id="evt_d1b_updated", type="customer.subscription.updated",
               data={"object": {"id": "sub_d1b_ro", "metadata": {"workspace_id": WR}}})
event("webhook without signature", updated, "")
event("webhook signed with another secret", updated,
      "t=1800000000,v1=5257a869e7ecebeda32affa62cdca3fa51cad7e77a0e56ff536d0ce8e108d8bd")
event("webhook with a stale signature", updated, "${stale_updated}")
event("webhook with a malformed signature", updated, "t=soon,v1=00")
event("webhook of an ignored event", body(id="evt_d1b_ignored", type="invoice.paid", data={"object": {"id": "in_1"}}),
      "${sig_ignored}")
event("webhook of a payment checkout", body(id="evt_d1b_payment", type="checkout.session.completed",
                                             data={"object": {"id": "cs_1", "subscription": None}}), "${sig_payment}")
event("webhook that is not JSON", "not json", "${sig_notjson}")
event("webhook without a type", body(id="evt_d1b_untyped"), "${sig_untyped}")
event("webhook that is an array", "[1,2]", "${sig_array}")
event("webhook of a subscription update", updated, "${sig_updated}")
event("webhook redelivered", updated, "${sig_updated}")
event("webhook of a completed checkout", body(id="evt_d1b_checkout", type="checkout.session.completed",
                                              data={"object": {"subscription": "sub_d1b_new", "client_reference_id": WT}}),
      "${sig_checkout}")
event("webhook naming no workspace", body(id="evt_d1b_deleted", type="customer.subscription.deleted",
                                          data={"object": {"id": "sub_d1b_x", "metadata": {"workspace_id": "nope"}}}),
      "${sig_deleted}")
http("webhook by GET", "GET", wh)

# The workspace delete queues the cancellation of a live subscription (hooks.CancelSubscriptionOnDelete).
http("delete the paid workspace", "DELETE", "/api/v1/workspaces/${wp}?expected_version=0", "bown")

scenario = {"version": 1, "name": "d1b-billing", "origin": ORIGIN, "vars": {}, "steps": steps}
out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__)), "d1b-billing.json")
with open(out, "w") as f:
    json.dump(scenario, f, indent=1, ensure_ascii=False)
    f.write("\n")
print(f"{out}: {len(steps)} steps")
