#!/usr/bin/env python3
"""Writes w5-w5d-ws.json: every websocket route (events, chat live, page collab, task collab) with missing, bad,
revoked and misused credentials, tickets for the wrong document, bad ids and bad query values. Base: the dev seed
(`migrate run --seed`, nothing else); the scenario makes its own page and task. Usage: w5-w5d-ws.py [OUT]"""
import json, sys
O = "http://127.0.0.1:8888"
steps = []
def http(method, path, body=None, capture=None, header=None, **extra):
    s = {"kind": "http", "method": method, "path": path}
    if header is not None: s["header"] = header
    if body is not None: s["json"] = body
    if capture: s["capture"] = capture
    steps.append({**s, **extra})
AUTH = {"authorization": "Bearer ${tok}"}
BADAUTH = {"authorization": "Bearer nope"}
ORIGIN = {"origin": O}
def login(email, var):
    http("POST", "/api/v1/auth/login", {"email": email, "password": "password"}, {var: "/session_token"}, header={})
login("test@example.com", "tok")
login("member@example.com", "tok_m")
login("member@example.com", "tok_gone")
http("POST", "/api/v1/auth/login", {"email": "test@example.com", "password": "password"}, header=ORIGIN)  # cookie
http("GET", "/api/v1/workspaces", capture={"ws": "/0/id"}, header=AUTH)
http("GET", "/api/v1/workspaces/${ws}/projects", capture={"proj": "/items/0/id"}, header=AUTH)
http("GET", "/api/v1/workspaces/${ws}/projects/${proj}/statuses", capture={"status": "/items/0/id"}, header=AUTH)
http("POST", "/api/v1/workspaces/${ws}/pages", {"title": "ws probe", "kind": "page"}, {"page": "/id"}, header={**AUTH, **ORIGIN})
http("POST", "/api/v1/workspaces/${ws}/tasks", {"project_id": "${proj}", "status_id": "${status}", "title": "ws probe task"}, {"task": "/id"}, header={**AUTH, **ORIGIN})
http("GET", "/api/v1/workspaces/${ws}/pages/${page}", capture={"epoch": "/collab_epoch"}, header=AUTH)
for kind, var in (("page", "tp"), ("task", "tt")):
    http("POST", "/api/v1/auth/socket-ticket", {"kind": kind, "id": "${%s}" % kind}, {var: "/ticket"}, header={**AUTH, **ORIGIN})
http("POST", "/api/v1/auth/socket-ticket", {"kind": "task", "id": "${page}"}, {"tw": "/ticket"}, header={**AUTH, **ORIGIN})  # wrong kind
http("POST", "/api/v1/auth/socket-ticket", {"kind": "page", "id": "${page}"}, {"t_extra": "/ticket"}, header={**AUTH, **ORIGIN})
http("POST", "/api/v1/auth/socket-ticket", {"kind": "page", "id": "${page}"}, {"t_cookie": "/ticket"}, header={**BADAUTH, **ORIGIN})  # a bad bearer: the cookie of the jar still signs in
http("POST", "/api/v1/auth/socket-ticket", {"kind": "bad", "id": "${page}"}, header={**AUTH, **ORIGIN})
http("POST", "/api/v1/auth/socket-ticket", {"kind": "page", "id": "nope"}, header={**AUTH, **ORIGIN})
http("POST", "/api/v1/auth/logout", header={"authorization": "Bearer ${tok_gone}", **ORIGIN})
n = [0]
def ws(name, path, header=None, frames=1, send=None):
    n[0] += 1; c = "c%d" % n[0]
    steps.append({"kind": "ws_open", "conn": c, "path": path, "header": {**ORIGIN, **(header or {})}, "note": name})
    if send:  # read the first frame before sending, so the order does not depend on a race
        steps.append({"kind": "ws_recv", "conn": c}); frames -= 1
    for s in (send or []): steps.append({"kind": "ws_send", "conn": c, **s})
    for _ in range(max(frames, 1 if send else 0)): steps.append({"kind": "ws_recv", "conn": c})
    steps.append({"kind": "ws_close", "conn": c})
ROUTES = {
    "events": "/api/v1/workspaces/${ws}/events",
    "live": "/api/v1/workspaces/${ws}/live",
    "page": "/api/v1/workspaces/${ws}/pages/${page}/collab?v=1&epoch=${epoch}",
    "task": "/api/v1/workspaces/${ws}/tasks/${task}/collab?v=1&epoch=${epoch}",
}
BAD = {"authorization": "Bearer nope"}
COOKIE_ONLY = {}  # the harness keeps the session cookie of the cookie login
for r, path in ROUTES.items():
    sep = "&" if "?" in path else "?"
    ws(f"{r}: no credential and no cookie jar entry", path)
    ws(f"{r}: bad bearer", path, BAD)
    ws(f"{r}: revoked bearer", path, {"authorization": "Bearer ${tok_gone}"})
    ws(f"{r}: bearer", path, AUTH, frames=2)
    ws(f"{r}: member bearer", path, {"authorization": "Bearer ${tok_m}"}, frames=2)
    ws(f"{r}: bad workspace id", path.replace("${ws}", "nope"), AUTH)
    ws(f"{r}: unknown workspace id", path.replace("${ws}", "01a23dc1-0000-7000-8000-0000000c0ffe"), AUTH)
    ws(f"{r}: text frame", path, AUTH, frames=2, send=[{"text": "not json"}])
    ws(f"{r}: binary frame", path, AUTH, frames=2, send=[{"binary": "AAECAw=="}])
    ws(f"{r}: oversize text frame (4 KiB)", path, AUTH, frames=2, send=[{"text": "x" * 4096}])
    ws(f"{r}: ticket on a route that takes none", path + sep + "ticket=${tp}", {})
for r in ("page", "task"):
    path, doc, good, other = ROUTES[r], r, "${tp}" if r == "page" else "${tt}", "${tt}" if r == "page" else "${tp}"
    ws(f"{r}: ticket", path + "&ticket=" + good, {}, frames=2)
    ws(f"{r}: ticket reused", path + "&ticket=" + good, {}, frames=2)
    ws(f"{r}: ticket and bearer", path + "&ticket=" + good, AUTH)
    ws(f"{r}: ticket and cookie header", path + "&ticket=" + good, {"cookie": "orbit_session_dev=x"})
    ws(f"{r}: ticket of the other kind", path + "&ticket=" + other, {})
    ws(f"{r}: ticket for the wrong document type", path + "&ticket=${tw}", {})
    ws(f"{r}: ticket garbage", path + "&ticket=garbage", {})
    ws(f"{r}: ticket empty", path + "&ticket=", {})
    ws(f"{r}: ticket truncated", path + "&ticket=" + good + "0", {})
    ws(f"{r}: v missing", path.replace("v=1&", ""), AUTH)
    ws(f"{r}: v=2", path.replace("v=1", "v=2"), AUTH)
    ws(f"{r}: v=abc", path.replace("v=1", "v=abc"), AUTH)
    ws(f"{r}: stale epoch", path.replace("${epoch}", "stale"), AUTH)
    ws(f"{r}: no epoch", path.replace("&epoch=${epoch}", ""), AUTH)
    ws(f"{r}: bad document id", path.replace("${" + r + "}", "nope"), AUTH)
    ws(f"{r}: unknown document id", path.replace("${" + r + "}", "01a23dc1-0000-7000-8000-0000000c0ffe"), AUTH)
ws("events: after=0", ROUTES["events"] + "?after=0", AUTH, frames=2)
ws("events: after=abc", ROUTES["events"] + "?after=abc", AUTH)
ws("events: after=99999999", ROUTES["events"] + "?after=99999999", AUTH, frames=2)
ws("live: after=abc", ROUTES["live"] + "?after=abc", AUTH)
ws("live: resume with unknown epoch", ROUTES["live"] + "?epoch=nope&after=1", AUTH, frames=2)
ws("live: unknown frame type", ROUTES["live"], AUTH, frames=3, send=[{"text": "{\"type\":\"nope\"}"}])
ws("live: typing for an unknown conversation", ROUTES["live"], AUTH, frames=3,
   send=[{"text": "{\"type\":\"typing\",\"conversation_id\":\"01a23dc1-0000-7000-8000-0000000c0ffe\"}"}])
ws("live: activity", ROUTES["live"], AUTH, frames=3, send=[{"text": "{\"type\":\"activity\",\"idle\":false}"}])
ws("live: activity with an unknown field", ROUTES["live"], AUTH, frames=3, send=[{"text": "{\"type\":\"activity\",\"idle\":false,\"x\":1}"}])
http("GET", "/api/v1/workspaces/${ws}/events", header=AUTH)  # a plain GET without Upgrade headers
http("GET", "/api/v1/workspaces/${ws}/live", header=AUTH)
http("GET", "/api/v1/workspaces/${ws}/pages/${page}/collab?v=1", header=AUTH)
http("GET", "/api/v1/workspaces/${ws}/tasks/${task}/collab?v=1", header=AUTH)
http("POST", "/api/v1/workspaces/${ws}/events", header={**AUTH, **ORIGIN})
http("HEAD", "/api/v1/workspaces/${ws}/events", header=AUTH)
http("HEAD", "/api/v1/workspaces/${ws}/live", header=AUTH)
for s in steps:
    s.pop("note", None)
json.dump({"version": 1, "name": "w5-w5d-ws", "description": __doc__.split("\n")[0], "origin": O, "steps": steps},
          open(sys.argv[1] if len(sys.argv) > 1 else "w5-w5d-ws.json", "w"), indent=1)
