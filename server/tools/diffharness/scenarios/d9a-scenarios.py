#!/usr/bin/env python3
"""Writes d9a-notion.json: the Notion import routes on the d9a-prep.sh base (list, view, tree, progress, start
validation, cancel, privacy, roles, auth, bad ids and bodies). No step sends a well-formed token that Notion could
check, so neither server calls api.notion.com. The Obsidian and Orbit imports run end to end in d9a-e2e.py."""
import json
import os

HERE = os.path.dirname(os.path.abspath(__file__))
N1 = "11111111-1111-4111-8111-111111111111"


def step(name, method, path, who="owner", body=None, raw=None):
    header = {"origin": "${origin}"}
    if who:
        header["authorization"] = "Bearer ${tok_%s}" % who
    s = {"kind": "http", "method": method, "path": path, "header": header, "name": name}
    if body is not None:
        s["json"] = body
    if raw is not None:
        header["content-type"] = "application/json"
        s["text"] = raw
    return s


def scenario():
    base = "/api/v1/workspaces/${ws}/imports/notion"
    imp = lambda n, suffix="": base + "/01a23dc1-0000-7000-8000-00000d9a00a" + str(n) + suffix
    ready, done, failed, members, running = imp(1), imp(2), imp(3), imp(4), imp(5)
    private = {"private": True}
    sel = lambda ids=None: {"all": True} if ids is None else {"notion_ids": ids}
    start = lambda selection, destination=private: {"selection": selection, "destination": destination}
    steps = [
        step("no session list", "GET", base, who=None),
        step("owner list", "GET", base),
        step("member list", "GET", base, who="member"),
        step("admin list", "GET", base, who="admin"),
        step("guest list", "GET", base, who="guest"),
        step("outsider list", "GET", base, who="outsider"),
        step("outsider list in own workspace", "GET", "/api/v1/workspaces/${foreign}/imports/notion",
             who="outsider"),
        step("ready", "GET", ready),
        step("ready with tree", "GET", ready + "?include=tree"),
        step("ready with unknown include", "GET", ready + "?include=nope"),
        step("ready with an unknown query", "GET", ready + "?other=1"),
        step("completed", "GET", done),
        step("completed with tree", "GET", done + "?include=tree"),
        step("failed", "GET", failed),
        step("importing with progress", "GET", running),
        step("member's import as owner", "GET", members),
        step("member's import as member", "GET", members, who="member"),
        step("owner's import as admin", "GET", ready, who="admin"),
        step("unknown import", "GET", base + "/01a23dc1-0000-7000-8000-0000000000ff"),
        step("malformed import id", "GET", base + "/not-a-uuid"),
        step("no session get", "GET", ready, who=None),
        step("create empty token", "POST", base, body={"token": ""}),
        step("create token with a space", "POST", base, body={"token": "has space"}),
        step("create token too long", "POST", base, body={"token": "x" * 600}),
        step("create token with a control char", "POST", base, body={"token": "ntn_\u0001"}),
        step("create without body", "POST", base, raw=""),
        step("create with broken json", "POST", base, raw="{"),
        step("create with wrong type", "POST", base, body={"token": 5}),
        step("create with an unknown field", "POST", base, body={"token": "", "x": 1}),
        step("create as guest", "POST", base, who="guest", body={"token": ""}),
        step("create without session", "POST", base, who=None, body={"token": ""}),
        step("start with nothing selected", "POST", ready + "/start", body=start(sel([]))),
        step("start with all false", "POST", ready + "/start", body=start({"all": False})),
        step("start with all and ids", "POST", ready + "/start", body=start({"all": True, "notion_ids": [N1]})),
        step("start with an unknown id", "POST", ready + "/start", body=start(sel(["missing"]))),
        step("start with broken json", "POST", ready + "/start", raw="{"),
        step("start without destination", "POST", ready + "/start", body={"selection": sel()}),
        step("start with private and teamspace", "POST", ready + "/start",
             body=start(sel(), {"private": True, "teamspace_id": "01a23dc1-0000-7000-8000-0000000000ff"})),
        step("start into an unknown teamspace", "POST", ready + "/start",
             body=start(sel(), {"teamspace_id": "01a23dc1-0000-7000-8000-0000000000ff"})),
        step("start under an unknown parent page", "POST", ready + "/start",
             body=start(sel(), {"parent_page_id": "01a23dc1-0000-7000-8000-0000000000ff"})),
        step("start with a malformed parent", "POST", ready + "/start", body=start(sel(), {"parent_page_id": "x"})),
        step("start a completed import", "POST", done + "/start", body=start(sel())),
        step("start the running import", "POST", running + "/start", body=start(sel())),
        step("start the member's import as owner", "POST", members + "/start", body=start(sel())),
        step("start as guest", "POST", ready + "/start", who="guest", body=start(sel())),
        step("start without session", "POST", ready + "/start", who=None, body=start(sel())),
        step("cancel the owner's import as member", "POST", ready + "/cancel", who="member"),
        step("cancel own import as member", "POST", members + "/cancel", who="member"),
        step("cancel a completed import", "POST", done + "/cancel"),
        step("cancel a failed import", "POST", failed + "/cancel"),
        step("cancel the running import", "POST", running + "/cancel"),
        step("running after cancel", "GET", running),
        step("cancel ready", "POST", ready + "/cancel"),
        step("cancel ready again", "POST", ready + "/cancel"),
        step("start after cancel", "POST", ready + "/start", body=start(sel())),
        step("cancelled", "GET", ready),
        step("cancel unknown", "POST", base + "/01a23dc1-0000-7000-8000-0000000000ff/cancel"),
        step("start unknown", "POST", base + "/01a23dc1-0000-7000-8000-0000000000ff/start", body=start(sel())),
        step("owner list after", "GET", base),
    ]
    return {"version": 1, "name": "d9a-notion",
            "description": "Hand-written: Notion import routes. Base: d9a-prep.sh (pass its --var flags).",
            "origin": "https://orbit.test", "vars": {}, "steps": steps}


with open(os.path.join(HERE, "d9a-notion.json"), "w") as out:
    json.dump(scenario(), out, indent=1, ensure_ascii=False)
    out.write("\n")
