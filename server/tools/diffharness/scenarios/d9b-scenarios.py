#!/usr/bin/env python3
"""Writes d9b-linear.json, d9b-asana.json and d9b-trello.json: the import routes of each source on the
d9b-prep.sh base (list, view, tree, start validation, cancel, privacy, roles, auth, bad ids and bodies). No step
sends a well-formed token, so neither server calls the source's API."""
import json
import os

HERE = os.path.dirname(os.path.abspath(__file__))
SOURCES = {
    # source: (id var, selection field, a selected id of the tree, create body with a malformed credential)
    "linear": ("lin", "team_ids", "t-eng", [{"token": ""}, {"token": "has space"}, {"token": "x" * 300}]),
    "asana": ("asa", "project_gids", "200", [{"token": ""}, {"token": "has space"}, {"token": "x" * 300}]),
    "trello": ("tre", "board_ids", "b1b1b1b1b1b1b1b1b1b1b1b1",
               [{"key": "", "token": ""}, {"key": "has space", "token": "abc"}, {"key": "abc", "token": "has space"}]),
}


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


def scenario(source):
    var, field, selected, bad_creates = SOURCES[source]
    base = "/api/v1/workspaces/${ws}/imports/" + source
    imp = lambda suffix: base + "/${" + var + "}" + suffix
    ready, done, failed, members = imp("0a1"), imp("0a2"), imp("0a3"), imp("0a4")
    steps = [
        step("no session list", "GET", base, who=None),
        step("owner list", "GET", base),
        step("member list", "GET", base, who="member"),
        step("admin list", "GET", base, who="admin"),
        step("guest list", "GET", base, who="guest"),
        step("outsider list", "GET", base, who="outsider"),
        step("outsider list in own workspace", "GET", "/api/v1/workspaces/${foreign}/imports/" + source,
             who="outsider"),
        step("ready", "GET", ready),
        step("ready with tree", "GET", ready + "?include=tree"),
        step("ready with unknown include", "GET", ready + "?include=nope"),
        step("completed", "GET", done),
        step("completed with tree", "GET", done + "?include=tree"),
        step("failed", "GET", failed),
        step("member's import as owner", "GET", members),
        step("member's import as member", "GET", members, who="member"),
        step("owner's import as admin", "GET", ready, who="admin"),
        step("unknown import", "GET", base + "/01a23dc1-0000-7000-8000-0000000000ff"),
        step("malformed import id", "GET", base + "/not-a-uuid"),
        step("import in a foreign workspace", "GET", "/api/v1/workspaces/${foreign}/imports/" + source + "/${" +
             var + "}0a1", who="outsider"),
        step("no session get", "GET", ready, who=None),
    ]
    if source == "linear":
        steps.append(step("importing, waiting out a rate limit", "GET", imp("0a5")))
    for i, body in enumerate(bad_creates):
        steps.append(step("create malformed %d" % i, "POST", base, body=body))
    steps += [
        step("create without body", "POST", base, raw=""),
        step("create with broken json", "POST", base, raw="{"),
        step("create with wrong type", "POST", base, body={"token": 5, "key": 5}),
        step("create as guest", "POST", base, who="guest", body=bad_creates[0]),
        step("create without session", "POST", base, who=None, body=bad_creates[0]),
        step("start with nothing selected", "POST", ready + "/start", body={field: []}),
        step("start with an unknown id", "POST", ready + "/start", body={field: ["missing"]}),
        step("start with broken json", "POST", ready + "/start", raw="{"),
        step("start without field", "POST", ready + "/start", body={}),
        step("start with too many", "POST", ready + "/start", body={field: ["x%d" % i for i in range(1001)]}),
        step("start a completed import", "POST", done + "/start", body={field: [selected]}),
        step("start the member's import as owner", "POST", members + "/start", body={field: [selected]}),
        step("start as guest", "POST", ready + "/start", who="guest", body={field: [selected]}),
        step("cancel the owner's import as member", "POST", ready + "/cancel", who="member"),
        step("cancel own import as member", "POST", members + "/cancel", who="member"),
        step("cancel a completed import", "POST", done + "/cancel"),
        step("cancel a failed import", "POST", failed + "/cancel"),
        step("cancel ready", "POST", ready + "/cancel"),
        step("cancel ready again", "POST", ready + "/cancel"),
        step("start after cancel", "POST", ready + "/start", body={field: [selected]}),
        step("cancelled", "GET", ready),
        step("cancel unknown", "POST", base + "/01a23dc1-0000-7000-8000-0000000000ff/cancel"),
        step("start unknown", "POST", base + "/01a23dc1-0000-7000-8000-0000000000ff/start", body={field: [selected]}),
    ]
    if source == "linear":
        steps.append(step("cancel the waiting run", "POST", imp("0a5") + "/cancel"))
    steps.append(step("owner list after", "GET", base))
    return {"version": 1, "name": "d9b-" + source,
            "description": "Hand-written: %s import routes. Base: d9b-prep.sh sqlite (pass its --var flags)." % source,
            "origin": "https://orbit.test", "vars": {}, "steps": steps}


for source in SOURCES:
    with open(os.path.join(HERE, "d9b-%s.json" % source), "w") as out:
        json.dump(scenario(source), out, indent=1)
        out.write("\n")
