#!/usr/bin/env python3
"""Writes the d8a-content-*.json scenarios: the public API's docs actions, doc comments, task comment edits,
teamspaces, task activity, trash, databases (rows, properties, views, links, templates, formulas), files and mail.

Base: d8a-content-prep.sh (sqlite or pg), which adds API tokens to the dev seed. Every step sends a bearer token;
the scenarios create their own docs, tasks and databases through the public API.

    python3 d8a-content-scenarios.py DIR
"""
import json
import re
import os
import sys

WS = "/api/public/v1/workspaces/${ws}"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row has


def tok(name):
    return {"authorization": "Bearer ${tok_%s}" % name}


class Scenario:
    def __init__(self, name):
        self.name = name
        self.steps = []

    def http(self, method, path, who="full", body=None, capture=None, text=None, multipart=None):
        step = {"kind": "http", "method": method, "path": WS + path}
        step["header"] = tok(who) if who else {}
        if body is not None:
            # A version variable (`*_v`, `*_v2`) is a number: write it unquoted, so the body is JSON text.
            encoded = json.dumps(body, ensure_ascii=False)
            numeric = re.sub(r'"(\$\{\w+_v\d*\})"', r"\1", encoded)
            if numeric == encoded:
                step["json"] = body
            else:
                text = numeric
        if text is not None:
            step["text"] = text
            step["header"]["content-type"] = "application/json"
        if multipart is not None:
            step["multipart"] = multipart
        if capture:
            step["capture"] = capture
        self.steps.append(step)

    def write(self, folder):
        doc = {"version": 1, "name": self.name, "origin": "http://127.0.0.1:8888", "vars": {}, "steps": self.steps}
        with open(os.path.join(folder, self.name + ".json"), "w") as out:
            json.dump(doc, out, indent=1, ensure_ascii=False)
            out.write("\n")


def setup_task(s, title="Trash me", prefix="t"):
    s.http("GET", "/projects", capture={"p1": "/items/0/id"})
    s.http("GET", "/projects/${p1}/statuses", capture={"st1": "/items/0/id"})
    s.http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": title},
           capture={prefix: "/id", prefix + "_ident": "/identifier", prefix + "_v": "/version"})


def docs():
    s = Scenario("d8a-content-docs")
    setup_task(s)
    # A project the granted token does not see, with a task.
    s.http("POST", "/projects", body={"name": "Hidden", "key": "HID"}, capture={"hid": "/id"})
    s.http("GET", "/projects/${hid}/statuses", capture={"hst": "/items/0/id"})
    s.http("POST", "/tasks", body={"project_id": "${hid}", "status_id": "${hst}", "title": "Secret"},
           capture={"ht": "/id"})

    # Task comment edits and deletes.
    s.http("POST", "/tasks/${t}/comments", body={"body": "First"}, capture={"c1": "/id", "c1_v": "/version"})
    path = "/tasks/${t}/comments/${c1}"
    s.http("PATCH", path, who="tread", body={"expected_version": "${c1_v}", "body": "no"})
    s.http("PATCH", path, who="bot", body={"expected_version": "${c1_v}", "body": "no"})
    s.http("PATCH", path, who="member", body={"expected_version": "${c1_v}", "body": "no"})
    s.http("PATCH", path, body={"expected_version": "${c1_v}", "body": "   "})
    s.http("PATCH", path, body={"expected_version": "${c1_v}"})
    s.http("PATCH", path, body={"expected_version": "${c1_v}", "body": "x", "extra": 1})
    s.http("PATCH", "/tasks/${t}/comments/not-an-id", body={"expected_version": 0, "body": "no"})
    s.http("PATCH", "/tasks/${t}/comments/" + MISSING, body={"expected_version": 0, "body": "no"})
    s.http("PATCH", "/tasks/NOPE-9/comments/${c1}", body={"expected_version": 0, "body": "no"})
    s.http("PATCH", path, body={"expected_version": "${c1_v}", "body": "Second @Nobody"})
    s.http("GET", "/tasks/${t}/comments", who="tread", capture={"c1_v2": "/items/0/version"})
    s.http("DELETE", path + "?expected_version=${c1_v}")
    s.http("DELETE", path)
    s.http("DELETE", path + "?expected_version=${c1_v2}", who="bot")
    s.http("DELETE", path + "?expected_version=${c1_v2}", who="member")
    s.http("DELETE", path + "?expected_version=${c1_v2}", who="tread")
    s.http("DELETE", path + "?expected_version=${c1_v2}")
    s.http("DELETE", path + "?expected_version=${c1_v2}")

    # Task activity: pages, the hidden project, scopes.
    s.http("PATCH", "/tasks/${t}", body={"expected_version": "${t_v}", "title": "Renamed task"})
    s.http("GET", "/tasks/${t}/activity", who="tread")
    s.http("GET", "/tasks/${t}/activity?limit=1", who="tread", capture={"act_cursor": "/next_cursor"})
    s.http("GET", "/tasks/${t}/activity?limit=1&cursor=${act_cursor}", who="tread")
    s.http("GET", "/tasks/${t}/activity?limit=0", who="tread")
    s.http("GET", "/tasks/${t}/activity?limit=101", who="tread")
    s.http("GET", "/tasks/${t}/activity?cursor=bogus", who="tread")
    s.http("GET", "/tasks/${t}/activity?limit=1&limit=2", who="tread")
    s.http("GET", "/tasks/${t}/activity?other=1", who="tread")
    s.http("GET", "/tasks/${t_ident}/activity", who="granted")
    s.http("GET", "/tasks/${ht}/activity", who="granted")
    s.http("GET", "/tasks/${ht}/activity", who="full")
    s.http("GET", "/tasks/${t}/activity", who="dread")
    s.http("GET", "/tasks/${t}/activity", who=None)

    # Teamspaces.
    s.http("GET", "/teamspaces", who="dread")
    s.http("GET", "/teamspaces", who="twrite")
    s.http("GET", "/teamspaces", who="bot")
    s.http("POST", "/teamspaces", body={"name": "Docs team", "icon": "📚"}, capture={"ts": "/id", "ts_v": "/version"})
    s.http("POST", "/teamspaces", body={"name": "   "})
    s.http("POST", "/teamspaces", body={"name": "x" * 101})
    s.http("POST", "/teamspaces", body={"name": "Ok", "icon": " "})
    s.http("POST", "/teamspaces", body={"name": "Ok", "icon": "x" * 65})
    s.http("POST", "/teamspaces", body={"icon": "x"})
    s.http("POST", "/teamspaces", who="dread", body={"name": "Read only"})
    s.http("POST", "/teamspaces", who="bot", body={"name": "Bot space"})
    s.http("GET", "/teamspaces", who="granted")
    tpath = "/teamspaces/${ts}"
    s.http("PATCH", tpath, body={"expected_version": 99, "name": "Stale"})
    s.http("PATCH", tpath, body={"expected_version": "${ts_v}", "name": " "})
    s.http("PATCH", tpath, body={"expected_version": "${ts_v}", "icon": ""})
    s.http("PATCH", tpath, who="granted", body={"expected_version": "${ts_v}", "project_id": "${hid}"})
    s.http("PATCH", tpath, body={"expected_version": "${ts_v}", "project_id": MISSING})
    s.http("PATCH", tpath, body={"expected_version": "${ts_v}", "name": " Renamed ", "icon": None},
           capture={"ts_v2": "/version"})
    s.http("PATCH", tpath, body={"expected_version": "${ts_v2}", "project_id": "${hid}"},
           capture={"ts_v3": "/version"})
    s.http("GET", "/teamspaces", who="granted")
    s.http("PATCH", tpath, body={"expected_version": "${ts_v3}", "project_id": None}, capture={"ts_v4": "/version"})
    s.http("PATCH", "/teamspaces/" + MISSING, body={"expected_version": 0, "name": "Ghost"})
    s.http("PATCH", "/teamspaces/bad", body={"expected_version": 0, "name": "Ghost"})
    s.http("POST", tpath + "/move", body={"expected_version": "${ts_v4}", "position": -1})
    s.http("POST", tpath + "/move", body={"expected_version": 99, "position": 0})
    s.http("POST", tpath + "/move", body={"expected_version": "${ts_v4}", "position": 0},
           capture={"ts_v5": "/items/0/version", "general": "/items/1/id", "general_v": "/items/1/version"})
    s.http("POST", "/teamspaces/${general}/move", body={"expected_version": "${general_v}", "position": 0},
           capture={"ts_v6": "/items/1/version"})
    s.http("POST", "/teamspaces", body={"name": "Busy"}, capture={"busy": "/id", "busy_v": "/version"})
    s.http("POST", "/docs", body={"title": "Lives in Busy", "teamspace_id": "${busy}"})
    s.http("DELETE", "/teamspaces/${busy}?expected_version=${busy_v}")
    s.http("DELETE", tpath + "?expected_version=${ts_v6}", who="member")
    s.http("DELETE", tpath + "?expected_version=99")
    s.http("DELETE", tpath)
    s.http("DELETE", tpath + "?expected_version=${ts_v6}", who="dread")
    s.http("DELETE", tpath + "?expected_version=${ts_v6}")
    s.http("DELETE", tpath + "?expected_version=${ts_v6}")

    # Doc actions.
    s.http("POST", "/docs", body={"title": "Spec", "markdown": "The plan is here.\n\n# Heading\n\n- item"},
           capture={"doc": "/id", "doc_v": "/version"})
    s.http("POST", "/docs", body={"title": "Child", "parent_id": "${doc}"}, capture={"child": "/id"})
    s.http("POST", "/docs", body={"title": "Grandchild", "parent_id": "${child}"})
    s.http("GET", "/docs/search?q=Spec", who="dread")
    s.http("GET", "/docs/search?q=", who="dread")
    s.http("GET", "/docs/search?q=" + "a" * 201, who="dread")
    s.http("GET", "/docs/search", who="dread")
    s.http("GET", "/docs/search?q=Spec", who="tread")
    s.http("GET", "/docs/search?q=Spec", who="bot")
    s.http("GET", "/docs/recent", who="dread")
    s.http("GET", "/docs/recent?limit=0", who="dread")
    s.http("GET", "/docs/recent?limit=51", who="dread")
    s.http("GET", "/docs/recent?limit=-1", who="dread")
    s.http("GET", "/docs/recent?limit=3", who="dread")
    s.http("GET", "/docs/favorites", who="dread")
    s.http("PUT", "/docs/${doc}/favorite")
    s.http("PUT", "/docs/${child}/favorite")
    s.http("PUT", "/docs/${doc}/favorite")
    s.http("PUT", "/docs/${doc}/favorite", who="dread")
    s.http("PUT", "/docs/${doc}/favorite", who="bot")
    s.http("PUT", "/docs/" + MISSING + "/favorite")
    s.http("PUT", "/docs/zzz/favorite")
    s.http("GET", "/docs/favorites", who="dread")
    s.http("POST", "/docs/favorites/${child}/move", body={"position": -1})
    s.http("POST", "/docs/favorites/${child}/move", body={"position": 0})
    s.http("POST", "/docs/favorites/${child}/move", body={"position": 9})
    s.http("POST", "/docs/favorites/${child}/move", body={})
    s.http("POST", "/docs/favorites/" + MISSING + "/move", body={"position": 0})
    s.http("DELETE", "/docs/${child}/favorite")
    s.http("DELETE", "/docs/${child}/favorite")
    s.http("DELETE", "/docs/${child}/favorite", who="dread")
    s.http("GET", "/docs/favorites", who="dread")
    s.http("GET", "/docs/${doc}/descendants", who="dread")
    s.http("GET", "/docs/" + MISSING + "/descendants", who="dread")
    s.http("GET", "/docs/${doc}/descendants", who="twrite")
    s.http("POST", "/docs/${doc}/duplicate", body={})
    s.http("POST", "/docs/${doc}/duplicate", body={"include_children": True}, capture={"copy": "/id"})
    s.http("POST", "/docs/${doc}/duplicate", body={"include_children": "yes"})
    s.http("POST", "/docs/${doc}/duplicate", who="dread", body={})
    s.http("POST", "/docs/" + MISSING + "/duplicate", body={})
    s.http("GET", "/docs/${copy}/descendants", who="dread")
    s.http("POST", "/docs/${copy}/lock", body={"locked": True})
    s.http("POST", "/docs/${copy}/lock", body={"locked": True})
    s.http("PATCH", "/docs/${copy}", body={"expected_version": 0, "title": "Locked?"})
    s.http("POST", "/docs/${copy}/lock", who="member", body={"locked": False}, capture={"copy_v": "/version"})
    s.http("POST", "/docs/${copy}/lock", body={})
    s.http("POST", "/docs/${copy}/lock", who="bot", body={"locked": True})
    s.http("GET", "/docs/${doc}/versions", who="dread")
    s.http("POST", "/docs/${doc}/versions/" + MISSING + "/restore", body={"expected_version": "${doc_v}"})
    s.http("POST", "/docs/${doc}/versions/" + MISSING + "/restore", body={"expected_version": 99})
    s.http("POST", "/docs/${doc}/versions/bad/restore", body={"expected_version": 0})
    s.http("POST", "/docs/${doc}/versions/" + MISSING + "/restore", who="dread", body={"expected_version": 0})

    # Doc comments.
    cpath = "/docs/${doc}/comments"
    s.http("GET", cpath, who="twrite")
    s.http("GET", cpath, who="dread")
    s.http("POST", cpath, body={"body": "Both", "quote": "plan", "thread_id": MISSING})
    s.http("POST", cpath, body={"body": "Neither"})
    s.http("POST", cpath, body={"body": " ", "quote": "plan"})
    s.http("POST", cpath, body={"body": "Long quote", "quote": "q" * 1001})
    s.http("POST", cpath, body={"body": "Blank quote", "quote": "  "})
    s.http("POST", cpath, who="dread", body={"body": "Read only", "quote": "plan"})
    s.http("POST", cpath, who="bot", body={"body": "Bot", "quote": "plan"})
    s.http("POST", "/docs/" + MISSING + "/comments", body={"body": "Ghost", "quote": "plan"})
    s.http("POST", cpath, body={"body": "Is this **final**?\n\n# A heading\n\n- a list item", "quote": "plan"},
           capture={"th": "/thread_id", "cm": "/id"})
    s.http("POST", cpath, body={"body": "Yes, see [docs](https://example.com)", "thread_id": "${th}"})
    s.http("POST", cpath, body={"body": "Reply to nothing", "thread_id": MISSING})
    s.http("POST", cpath, who="member", body={"body": "Member reply", "thread_id": "${th}"},
           capture={"mcm": "/id"})
    s.http("GET", cpath, who="dread")
    thpath = "/docs/${doc}/threads/${th}"
    s.http("PATCH", thpath + "/comments/${cm}", body={"body": "Edited _here_"})
    s.http("PATCH", thpath + "/comments/${cm}", body={"body": ""})
    s.http("PATCH", thpath + "/comments/${cm}", who="member", body={"body": "Not mine"})
    s.http("PATCH", thpath + "/comments/" + MISSING, body={"body": "Ghost"})
    s.http("PATCH", "/docs/${doc}/threads/" + MISSING + "/comments/${cm}", body={"body": "Ghost"})
    s.http("PATCH", thpath + "/comments/${cm}", who="dread", body={"body": "Read only"})
    s.http("POST", thpath + "/resolve")
    s.http("POST", thpath + "/resolve")
    s.http("POST", thpath + "/reopen", who="member")
    s.http("POST", thpath + "/resolve", who="dread")
    s.http("POST", "/docs/${doc}/threads/" + MISSING + "/resolve")
    s.http("DELETE", thpath, who="member")
    s.http("DELETE", thpath + "/comments/${cm}", who="member")
    s.http("DELETE", thpath + "/comments/${mcm}", who="member")
    s.http("DELETE", thpath + "/comments/${mcm}", who="member")
    s.http("GET", cpath, who="dread")
    s.http("DELETE", thpath, who="dread")
    s.http("DELETE", thpath)
    s.http("DELETE", thpath)
    s.http("GET", cpath, who="dread")

    # Doc trash: list, restore, purge, empty.
    s.http("GET", "/docs/${doc}", capture={"doc_v2": "/version"})
    s.http("DELETE", "/docs/${doc}?expected_version=${doc_v2}")
    s.http("GET", "/docs/trash", who="tread")
    s.http("GET", "/docs/trash", who="dread", capture={"trash_v": "/items/0/version"})
    s.http("GET", "/docs/trash", who="bot")
    s.http("POST", "/docs/${doc}/restore", body={"expected_version": 99})
    s.http("POST", "/docs/${doc}/restore", body={})
    s.http("POST", "/docs/${doc}/restore", who="dread", body={"expected_version": "${trash_v}"})
    s.http("POST", "/docs/${child}/restore", body={"expected_version": 0})
    s.http("POST", "/docs/" + MISSING + "/restore", body={"expected_version": 0})
    s.http("POST", "/docs/${doc}/restore", body={"expected_version": "${trash_v}"}, capture={"doc_v3": "/version"})
    s.http("POST", "/docs/${doc}/restore", body={"expected_version": "${trash_v}"})
    s.http("DELETE", "/docs/${child}/permanent?expected_version=0")
    s.http("DELETE", "/docs/" + MISSING + "/permanent?expected_version=0")
    s.http("DELETE", "/docs/${doc}?expected_version=${doc_v3}")
    s.http("GET", "/docs/trash", who="dread", capture={"trash_v2": "/items/0/version"})
    s.http("DELETE", "/docs/${doc}/permanent?expected_version=99")
    s.http("DELETE", "/docs/${doc}/permanent")
    s.http("DELETE", "/docs/${doc}/permanent?expected_version=${trash_v2}", who="dread")
    s.http("DELETE", "/docs/${doc}/permanent?expected_version=${trash_v2}", who="member")
    s.http("DELETE", "/docs/${doc}/permanent?expected_version=${trash_v2}")
    s.http("DELETE", "/docs/${doc}/permanent?expected_version=${trash_v2}")
    s.http("GET", "/docs/${copy}", capture={"copy_v2": "/version"})
    s.http("DELETE", "/docs/${copy}?expected_version=${copy_v2}")
    s.http("POST", "/docs/trash/empty", who="dread")
    s.http("POST", "/docs/trash/empty", who="member")
    s.http("POST", "/docs/trash/empty")
    s.http("GET", "/docs/trash", who="dread")

    # Task trash: list, read, restore.
    s.http("GET", "/tasks/${t}", capture={"t_v2": "/version"})
    s.http("DELETE", "/tasks/${t}?expected_version=${t_v2}")
    s.http("GET", "/tasks/${ht}", capture={"ht_v": "/version"})
    s.http("DELETE", "/tasks/${ht}?expected_version=${ht_v}")
    s.http("GET", "/tasks/trash", who="tread")
    s.http("GET", "/tasks/trash", who="granted")
    s.http("GET", "/tasks/trash?limit=1", who="tread", capture={"trash_cursor": "/next_cursor"})
    s.http("GET", "/tasks/trash?limit=1&cursor=${trash_cursor}", who="tread")
    s.http("GET", "/tasks/trash?limit=0", who="tread")
    s.http("GET", "/tasks/trash", who="dread")
    s.http("GET", "/tasks/trash/${t_ident}", who="tread", capture={"tt_v": "/version"})
    s.http("GET", "/tasks/trash/${t}", who="granted")
    s.http("GET", "/tasks/trash/${ht}", who="granted")
    s.http("GET", "/tasks/trash/${ht}", who="tread")
    s.http("GET", "/tasks/trash/NOPE-1", who="tread")
    s.http("GET", "/tasks/trash/${t}", who="dread")
    s.http("POST", "/tasks/${t}/restore", who="tread", body={"expected_version": "${tt_v}"})
    s.http("POST", "/tasks/${t}/restore", body={"expected_version": 99})
    s.http("POST", "/tasks/${t}/restore", body={"expected_version": -1})
    s.http("POST", "/tasks/${ht}/restore", who="granted", body={"expected_version": 0})
    s.http("POST", "/tasks/${t_ident}/restore", body={"expected_version": "${tt_v}"})
    s.http("POST", "/tasks/${t}/restore", body={"expected_version": "${tt_v}"})
    s.http("GET", "/tasks/${t}", who="tread")
    return s


def databases():
    s = Scenario("d8a-content-db")
    s.http("POST", "/databases", body={"title": "Tracker", "properties": [
        {"name": "Status", "type": "select", "config": {"options": ["Open", "Done"]}},
        {"name": "Points", "type": "number"}]}, capture={"db": "/id", "view": "/views/0/id"})
    s.http("POST", "/databases", body={"title": "Plain"}, capture={"plain": "/id"})
    s.http("POST", "/databases", body={"title": "x" * 300})
    s.http("POST", "/databases", body={"title": "Bad", "properties": [{"name": "", "type": "text"}]})
    s.http("POST", "/databases", body={"title": "Bad", "properties": [{"name": "Q", "type": "nope"}]})
    s.http("POST", "/databases", body={"title": "Bad", "views": [{"name": "V", "type": "nope"}]})
    s.http("POST", "/databases", body={"title": "Bad", "unknown": 1})
    s.http("POST", "/databases", who="dread", body={"title": "Read only"})
    s.http("POST", "/databases", who="bot", body={"title": "Bot"})
    s.http("POST", "/databases", body={"title": "Nested", "parent_id": MISSING})
    s.http("GET", "/docs/${db}/database", who="dread")
    s.http("GET", "/docs/" + MISSING + "/database", who="dread")
    s.http("GET", "/docs/bad/database", who="dread")
    s.http("GET", "/docs/${db}/database", who="tread")

    # Rows.
    rows = "/docs/${db}/rows"
    s.http("POST", rows, body={"title": "First", "values": {"Status": "Open", "Points": 3}}, capture={"r1": "/id"})
    s.http("POST", rows, body={"title": "Second", "values": {"Points": 5}, "markdown": "Row **body**"},
           capture={"r2": "/id"})
    s.http("POST", rows, body={"title": "Third"}, capture={"r3": "/id"})
    s.http("POST", rows, body={"title": "Bad", "values": {"Nope": 1}})
    s.http("POST", rows, body={"title": "Bad", "values": {"Points": "many"}})
    s.http("POST", rows, body={"title": "Bad", "values": {"Status": "Unknown option"}})
    s.http("POST", rows, body={"title": "Bad", "template_id": MISSING})
    s.http("POST", rows, who="dread", body={"title": "Read only"})
    s.http("POST", "/docs/" + MISSING + "/rows", body={"title": "Ghost"})
    s.http("PATCH", rows + "/${r1}", body={"values": {"Points": 8}, "title": "First!"})
    s.http("PATCH", rows + "/${r1}", body={})
    s.http("PATCH", rows + "/${r1}", body={"title": "  "})
    s.http("PATCH", rows + "/${r1}", body={"values": {"Nope": 2}})
    s.http("PATCH", rows + "/" + MISSING, body={"title": "Ghost"})
    s.http("PATCH", "/docs/${plain}/rows/${r1}", body={"title": "Wrong db"})
    s.http("POST", rows + "/${r3}/move", body={})
    s.http("POST", rows + "/${r3}/move", body={"after_row_id": "${r1}", "values": {"Status": "Done"}})
    s.http("POST", rows + "/${r3}/move", body={"after_row_id": "${r3}"})
    s.http("POST", rows + "/${r3}/move", body={"after_row_id": MISSING})
    s.http("POST", rows + "/" + MISSING + "/move", body={})

    # Query.
    q = "/docs/${db}/database/query"
    s.http("POST", q, who="dread", body={})
    s.http("POST", q, who="dread", body={"limit": 1}, capture={"qcur": "/next_cursor"})
    s.http("POST", q, who="dread", body={"limit": 1, "cursor": "${qcur}"})
    s.http("POST", q, who="dread", body={"cursor": "c" * 201})
    s.http("POST", q, who="dread", body={"cursor": "bogus"})
    s.http("POST", q, who="dread", body={"filter": {"property_id": "Points", "op": "gt", "value": 4}})
    s.http("POST", q, who="dread", body={"filter": {"property_id": "Nope", "op": "eq", "value": 1}})
    s.http("POST", q, who="dread", body={"sorts": [{"property_id": "Points", "direction": "desc"}]})
    s.http("POST", q, who="dread", body={"view_id": "${view}", "tz": "Europe/Budapest"})
    s.http("POST", q, who="dread", body={"tz": "Mars/Base"})
    s.http("POST", q, who="dread", body={"limit": -1})
    s.http("POST", q, who="dread", body={"limit": 0})
    s.http("POST", q, who="tread", body={})

    # Properties.
    props = "/docs/${db}/database/properties"
    s.http("POST", props, body={"name": "Due", "type": "date"}, capture={"due": "/id"})
    s.http("POST", props, body={"name": "Tags2", "type": "multi_select", "config": {"options": ["a", "b"]},
                                "position": 0})
    s.http("POST", props, body={"name": "Due", "type": "date"})
    s.http("POST", props, body={"name": "Bad", "type": "title"})
    s.http("POST", props, body={"name": "Bad"})
    s.http("POST", props, body={"name": "Calc", "type": "formula", "config": {"expression": "prop(\"Points\") *"}})
    s.http("POST", props, body={"name": "Calc", "type": "formula", "config": {"expression": "prop(\"Points\") * 2"}})
    s.http("POST", props, who="dread", body={"name": "Read only", "type": "text"})
    s.http("PATCH", props + "/Status", body={"add_options": ["Blocked"], "dry_run": True})
    s.http("PATCH", props + "/Status", body={"add_options": ["Blocked"]})
    s.http("PATCH", props + "/Points", body={"type": "text", "dry_run": True})
    s.http("PATCH", props + "/Points", body={"name": "Score", "position": 1})
    s.http("PATCH", props + "/Name", body={"type": "number"})
    s.http("PATCH", props + "/Nope", body={"name": "x"})
    s.http("PATCH", props + "/Status", body={"config": {"options": []}, "add_options": ["x"]})
    s.http("DELETE", props + "/Name")
    s.http("DELETE", props + "/Nope")
    s.http("DELETE", props + "/${due}", who="dread")
    s.http("DELETE", props + "/${due}")

    # Formula preview.
    f = "/docs/${db}/database/formula/preview"
    s.http("POST", f, who="dread", body={"expression": "prop(\"Score\") + 1"})
    s.http("POST", f, who="dread", body={"expression": "prop(\"Score\") +"})
    s.http("POST", f, who="dread", body={"expression": "  "})
    s.http("POST", f, who="dread", body={"expression": "1", "tz": "Nowhere/Here"})
    s.http("POST", f, who="dread", body={"expression": "now()", "tz": "Europe/Budapest", "property_id": MISSING})
    s.http("POST", f, who="tread", body={"expression": "1"})

    # Templates.
    t = "/docs/${db}/database/templates"
    s.http("POST", t, body={"name": "Bug", "from_row_id": "${r2}"}, capture={"tpl": "/id"})
    s.http("POST", t, body={"name": "Empty"}, capture={"tpl2": "/id"})
    s.http("POST", t, body={"name": " "})
    s.http("POST", t, body={"name": "Ghost", "from_row_id": MISSING})
    s.http("POST", t, who="dread", body={"name": "Read only"})
    s.http("PATCH", t + "/${tpl}", body={"name": "Bug report", "position": 1})
    s.http("PATCH", t + "/${tpl}", body={})
    s.http("PATCH", t + "/${tpl}", body={"position": -1})
    s.http("PATCH", t + "/" + MISSING, body={"name": "Ghost"})
    s.http("POST", rows, body={"title": "From template", "template_id": "${tpl}", "markdown": "Own body"})
    s.http("POST", rows, body={"template_id": "${tpl}"})
    s.http("DELETE", t + "/${tpl2}", who="dread")
    s.http("DELETE", t + "/${tpl2}")
    s.http("DELETE", t + "/${tpl2}")

    # Views.
    v = "/docs/${db}/database/views"
    s.http("GET", v, who="dread")
    s.http("GET", v + "?link_id=" + MISSING, who="dread")
    s.http("GET", v + "?link_id=bad", who="dread")
    s.http("GET", v + "/${view}", who="dread")
    s.http("GET", v + "/" + MISSING, who="dread")
    s.http("POST", v, body={"name": "Board", "type": "board", "group_by": "Status"}, capture={"board": "/id"})
    s.http("POST", v, body={"name": "List", "type": "list", "columns": ["Score"],
                            "sorts": [{"property_id": "Score", "direction": "asc"}]})
    s.http("POST", v, body={"name": "", "type": "table"})
    s.http("POST", v, body={"name": "Bad", "type": "board", "group_by": "Nope"})
    s.http("POST", v, body={"name": "Bad", "extra": True})
    s.http("POST", v, who="dread", body={"name": "Read only"})
    s.http("PATCH", v + "/${board}", body={"name": "Kanban", "position": 0,
                                           "filter": {"property_id": "Score", "op": "is_not_empty"}})
    s.http("PATCH", v + "/${board}", body={"columns": ["Nope"]})
    s.http("PATCH", v + "/" + MISSING, body={"name": "Ghost"})
    s.http("DELETE", v + "/${board}", who="dread")
    s.http("DELETE", v + "/${board}")
    s.http("DELETE", v + "/${board}")

    # Linked views.
    s.http("POST", "/docs", body={"title": "Host", "markdown": "Intro"}, capture={"host": "/id"})
    l = "/docs/${db}/database/links"
    s.http("POST", l, body={"host_page_id": "${host}"}, capture={"link": "/link_id", "lview": "/views/0/id"})
    s.http("POST", l, body={"host_page_id": "${db}"})
    s.http("POST", l, body={"host_page_id": MISSING})
    s.http("POST", l, body={"host_page_id": "${host}", "from_view_id": MISSING})
    s.http("POST", l, body={})
    s.http("POST", l, who="dread", body={"host_page_id": "${host}"})
    s.http("GET", "/docs/${host}", who="dread")
    s.http("GET", v + "?link_id=${link}", who="dread")
    s.http("POST", v + "?link_id=${link}", body={"name": "Linked list", "type": "list"}, capture={"lv2": "/id"})
    s.http("PATCH", v + "/${lv2}?link_id=${link}", body={"name": "Renamed linked"})
    s.http("DELETE", v + "/${lv2}?link_id=${link}")
    s.http("DELETE", v + "/${lview}?link_id=${link}")
    s.http("DELETE", l + "/" + MISSING)
    s.http("DELETE", l + "/${link}", who="dread")
    s.http("DELETE", l + "/${link}")
    s.http("DELETE", l + "/${link}")
    s.http("GET", "/docs/${host}", who="dread")

    # Trash rows.
    s.http("POST", rows + "/trash", body={"row_ids": []})
    s.http("POST", rows + "/trash", body={"row_ids": ["bad"]})
    s.http("POST", rows + "/trash", who="dread", body={"row_ids": ["${r1}"]})
    s.http("POST", rows + "/trash", body={"row_ids": ["${r1}", "${r2}", MISSING]})
    s.http("POST", rows + "/trash", body={"row_ids": ["${r1}"]})
    s.http("POST", q, who="dread", body={})
    s.http("GET", "/docs/${db}/database", who="dread")
    return s


PNG = ("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg==")


def file_part(name="file", filename="note.txt", text="hello file"):
    return [{"name": name, "filename": filename, "content_type": "text/plain", "text": text}]


def files():
    s = Scenario("d8a-content-files")
    setup_task(s, title="With files")
    s.http("POST", "/tasks/${t}/comments", body={"body": "Has files"}, capture={"c1": "/id"})
    s.http("POST", "/tasks/${t}/comments", who="member", body={"body": "Member comment"}, capture={"mc": "/id"})
    a = "/tasks/${t}/attachments"
    s.http("POST", a, multipart=file_part(), capture={"f1": "/id"})
    s.http("POST", a, multipart=[{"name": "file", "filename": "dot.png", "content_type": "image/png",
                                  "binary": PNG}], capture={"f2": "/id"})
    s.http("POST", a, multipart=file_part(name="other"))
    s.http("POST", a, multipart=file_part() + file_part(filename="two.txt"))
    s.http("POST", a, multipart=file_part(filename=""))
    s.http("POST", a, body={"file": "x"})
    s.http("POST", a, who="bot", multipart=file_part())
    s.http("POST", a, who="tread", multipart=file_part())
    s.http("POST", "/tasks/NOPE-1/attachments", multipart=file_part())
    s.http("GET", a, who="tread")
    s.http("GET", a + "?limit=1", who="tread", capture={"fcur": "/next_cursor"})
    s.http("GET", a + "?limit=1&cursor=${fcur}", who="tread")
    s.http("GET", a + "?cursor=bogus", who="tread")
    s.http("GET", a, who="dread")
    s.http("GET", a + "/${f1}/download", who="tread")
    s.http("GET", a + "/${f2}/download", who="tread")
    s.http("GET", a + "/" + MISSING + "/download", who="tread")
    s.http("GET", a + "/bad/download", who="tread")
    ca = "/tasks/${t}/comments/${c1}/attachments"
    s.http("POST", ca, multipart=file_part(filename="c.txt"), capture={"cf": "/id"})
    s.http("POST", "/tasks/${t}/comments/${mc}/attachments", multipart=file_part(filename="m.txt"))
    s.http("POST", ca, who="member", multipart=file_part(filename="m.txt"))
    s.http("POST", "/tasks/${t}/comments/" + MISSING + "/attachments", multipart=file_part())
    s.http("GET", ca, who="tread")
    s.http("GET", ca + "/${cf}/download", who="tread")
    s.http("GET", ca + "/${f1}/download", who="tread")
    s.http("DELETE", ca + "/${cf}", who="member")
    s.http("DELETE", ca + "/${cf}", who="bot")
    s.http("DELETE", ca + "/${cf}")
    s.http("DELETE", ca + "/${cf}")
    s.http("DELETE", a + "/${f1}", who="tread")
    s.http("DELETE", a + "/${f1}")
    s.http("GET", a, who="tread")

    s.http("POST", "/docs", body={"title": "Doc with files"}, capture={"doc": "/id", "doc_v": "/version"})
    df = "/docs/${doc}/files"
    s.http("POST", df, multipart=file_part(filename="d.txt"), capture={"df1": "/id"})
    s.http("POST", df, multipart=file_part(name="nope"))
    s.http("POST", df, who="dread", multipart=file_part())
    s.http("POST", df, who="bot", multipart=file_part())
    s.http("POST", "/docs/" + MISSING + "/files", multipart=file_part())
    s.http("GET", df + "/${df1}", who="dread")
    s.http("GET", df + "/" + MISSING, who="dread")
    s.http("GET", df + "/${df1}", who="tread")
    s.http("POST", "/docs/${doc}/lock", body={"locked": True})
    s.http("POST", df, multipart=file_part(filename="locked.txt"))
    return s


def mail():
    s = Scenario("d8a-content-mail")
    m = "/mail"
    # The dev seed: dev@ (the owner's), member@ (member's) and support@ (shared) mailboxes with sample mail.
    s.http("GET", m + "/mailboxes", who="mail", capture={"mb": "/items/0/id", "shared": "/items/1/id"})
    s.http("GET", m + "/mailboxes", who="mmember", capture={"mmb": "/items/0/id"})
    for who in ("mread", "tread", "mbot", "mmember", None):
        s.http("GET", m + "/mailboxes", who=who)
    s.http("GET", m + "/threads?mailbox_id=${mb}", who="mail",
           capture={"th": "/items/0/id", "th2": "/items/1/id", "th3": "/items/2/id"})
    s.http("GET", m + "/threads?mailbox_id=${mb}&limit=1", who="mread", capture={"tcur": "/next_cursor"})
    s.http("GET", m + "/threads?mailbox_id=${mb}&limit=1&cursor=${tcur}", who="mread")
    for query in ("", "?folder=inbox", "?folder=archive", "?folder=bogus", "?limit=0", "?limit=101", "?limit=-1",
                  "?starred=true", "?unread=true", "?sent=true", "?sent=yes", "?label_id=" + MISSING,
                  "?mailbox_id=bad", "?mailbox_id=" + MISSING, "?mailbox_id=${mmb}", "?cursor=bogus", "?extra=1"):
        s.http("GET", m + "/threads" + query, who="mread")
    s.http("GET", m + "/threads", who="mmember")
    s.http("GET", m + "/threads", who="mbot")
    s.http("GET", m + "/threads/${th}", who="mread", capture={"msg": "/messages/0/id"})
    s.http("GET", m + "/threads/${th2}", who="mread")
    s.http("GET", m + "/threads/" + MISSING, who="mread")
    s.http("GET", m + "/threads/bad", who="mread")
    s.http("GET", m + "/threads/${th}", who="mmember")
    s.http("GET", m + "/threads/${th}", who="tread")
    for query in ("?q=invoice", "?q=", "", "?q=from:sam&limit=1", "?q=" + "x" * 1001, "?q=report&cursor=bogus",
                  "?limit=0"):
        s.http("GET", m + "/search" + query, who="mread")
    s.http("GET", m + "/counts", who="mread")
    s.http("GET", m + "/counts", who="mmember")
    s.http("GET", m + "/counts", who="mbot")

    # Attachments: the seed's invoice thread has one.
    s.http("GET", m + "/threads?mailbox_id=${mb}&q=x", who="mread")
    s.http("GET", m + "/search?q=invoice", who="mread", capture={"inv": "/items/0/id"})
    s.http("GET", m + "/threads/${inv}", who="mread", capture={"att": "/messages/0/attachments/0/id"})
    s.http("GET", m + "/attachments/${att}", who="mread")
    s.http("GET", m + "/attachments/${att}", who="mmember")
    s.http("GET", m + "/attachments/" + MISSING, who="mread")
    s.http("GET", m + "/attachments/bad", who="mread")
    s.http("GET", m + "/attachments/${att}", who="tread")

    # Labels: the owner manages mail; a member does not.
    s.http("GET", m + "/labels", who="mread")
    s.http("POST", m + "/labels", who="mail", body={"name": "Clients", "color": "#AABBCC"}, capture={"lab": "/id"})
    s.http("POST", m + "/labels", who="mail", body={"name": "Clients", "color": "#aabbcc"})
    s.http("POST", m + "/labels", who="mail", body={"name": "Bad", "color": "red"})
    s.http("POST", m + "/labels", who="mail", body={"name": "", "color": "#000000"})
    s.http("POST", m + "/labels", who="mail", body={"name": "No color"})
    s.http("POST", m + "/labels", who="mmember", body={"name": "Mine", "color": "#000000"})
    s.http("POST", m + "/labels", who="mread", body={"name": "Read", "color": "#000000"})
    s.http("PATCH", m + "/labels/${lab}", who="mail", body={"color": "#112233"})
    s.http("PATCH", m + "/labels/${lab}", who="mail", body={"name": "Customers"})
    s.http("PATCH", m + "/labels/" + MISSING, who="mail", body={"name": "Gone"})
    s.http("PATCH", m + "/labels/${lab}", who="mail", body={"name": "x", "extra": 1})
    s.http("POST", m + "/labels", who="mail", body={"name": "Temp", "color": "#000000"}, capture={"lab2": "/id"})
    s.http("DELETE", m + "/labels/${lab2}", who="mmember")
    s.http("DELETE", m + "/labels/${lab2}", who="mail")
    s.http("DELETE", m + "/labels/${lab2}", who="mail")
    s.http("GET", m + "/labels", who="mmember")

    # Thread changes.
    t = m + "/threads/${th}"
    s.http("PATCH", t, who="mail", body={"read": True, "starred": True})
    s.http("PATCH", t, who="mail", body={"add_labels": ["${lab}"]})
    s.http("PATCH", t, who="mail", body={"add_labels": ["bad"]})
    s.http("PATCH", t, who="mail", body={"remove_labels": ["bad"]})
    s.http("PATCH", t, who="mail", body={"add_labels": [MISSING]})
    s.http("PATCH", t, who="mail", body={"folder": "archive"})
    s.http("PATCH", t, who="mail", body={"folder": "nowhere"})
    s.http("PATCH", t, who="mail", body={"folder": "inbox", "restore": True})
    s.http("PATCH", t, who="mail", body={"unknown": True})
    s.http("PATCH", t, who="mail", text="not json")
    s.http("PATCH", t, who="mread", body={"read": False})
    s.http("PATCH", t, who="mmember", body={"read": False})
    s.http("PATCH", m + "/threads/" + MISSING, who="mail", body={"read": False})
    s.http("GET", m + "/threads?label_id=${lab}", who="mread")
    s.http("GET", m + "/threads?starred=true&mailbox_id=${mb}", who="mread")
    b = m + "/threads/bulk"
    s.http("POST", b, who="mail", body={"ids": ["${th2}", "${th3}"], "read": True})
    s.http("POST", b, who="mail", body={"ids": ["${th2}", MISSING], "starred": True})
    s.http("POST", b, who="mail", body={"ids": ["bad"], "read": True})
    s.http("POST", b, who="mail", body={"ids": [], "read": True})
    s.http("POST", b, who="mail", body={"read": True})
    s.http("POST", b, who="mail", body={"ids": ["${th2}"], "folder": "trash"})
    s.http("POST", b, who="mail", body={"ids": ["${th2}"], "restore": True})
    s.http("POST", b, who="mread", body={"ids": ["${th2}"], "read": True})
    s.http("POST", b, who="mmember", body={"ids": ["${th2}"], "read": False})
    s.http("GET", m + "/counts", who="mread")

    # Settings: a long undo time keeps every send held, so nothing leaves during the scenario.
    s.http("GET", m + "/settings", who="mread")
    s.http("PUT", m + "/settings", who="mail", body={"undo_send_seconds": 30})
    s.http("PUT", m + "/settings", who="mail", body={"undo_send_seconds": 7})
    s.http("PUT", m + "/settings", who="mail", body={})
    s.http("PUT", m + "/settings", who="mread", body={"undo_send_seconds": 30})
    s.http("PUT", m + "/settings", who="mbot", body={"undo_send_seconds": 30})
    s.http("GET", m + "/settings", who="mail")

    # From addresses and signatures.
    s.http("GET", m + "/from-addresses", who="mread", capture={"addr": "/items/0/address_id"})
    s.http("GET", m + "/from-addresses?thread_id=${th}", who="mread")
    s.http("GET", m + "/from-addresses?thread_id=" + MISSING, who="mread")
    s.http("GET", m + "/from-addresses?thread_id=bad", who="mread")
    s.http("GET", m + "/from-addresses", who="mmember", capture={"maddr": "/items/0/address_id"})
    sig = m + "/signatures/${addr}"
    s.http("GET", sig, who="mread")
    s.http("PUT", sig, who="mail", body={"body_html": "<p>Best, <b>Dev</b></p><script>x()</script>"})
    s.http("PUT", sig, who="mail", body={"body_html": "x" * 20001})
    s.http("PUT", sig, who="mail", body={})
    s.http("PUT", sig, who="mread", body={"body_html": "<p>no</p>"})
    s.http("GET", sig, who="mread")
    s.http("GET", m + "/signatures/${maddr}", who="mail")
    s.http("GET", m + "/signatures/" + MISSING, who="mread")
    s.http("GET", m + "/from-addresses", who="mread")
    s.http("DELETE", m + "/signatures/${maddr}", who="mail")
    s.http("DELETE", sig, who="mail")
    s.http("DELETE", sig, who="mail")
    s.http("GET", sig, who="mread")

    # Snippets.
    s.http("GET", m + "/snippets", who="mread")
    s.http("POST", m + "/snippets", who="mail", body={"name": "Thanks", "body_html": "<p>Thank you!</p>"},
           capture={"snip": "/id"})
    s.http("POST", m + "/snippets", who="mail", body={"name": "Empty"})
    s.http("POST", m + "/snippets", who="mail", body={"name": "  ", "body_html": "x"})
    s.http("POST", m + "/snippets", who="mail", body={"body_html": "x"})
    s.http("POST", m + "/snippets", who="mread", body={"name": "No"})
    s.http("PATCH", m + "/snippets/${snip}", who="mail", body={"name": "Thanks a lot"})
    s.http("PATCH", m + "/snippets/${snip}", who="mail", body={"body_html": "<p>Many thanks</p>"})
    s.http("PATCH", m + "/snippets/${snip}", who="mmember", body={"name": "Mine"})
    s.http("PATCH", m + "/snippets/" + MISSING, who="mail", body={"name": "Gone"})
    s.http("GET", m + "/snippets", who="mread")
    s.http("DELETE", m + "/snippets/${snip}", who="mmember")
    s.http("DELETE", m + "/snippets/${snip}", who="mail")
    s.http("DELETE", m + "/snippets/${snip}", who="mail")

    # Contacts.
    for query in ("?q=sam", "?q=", "", "?q=orbit", "?q=" + "x" * 321, "?q=x&y=1"):
        s.http("GET", m + "/contacts" + query, who="mread")
    s.http("GET", m + "/contacts?q=dana", who="mmember")

    # Drafts: a new message, a reply, files, a check, sends and their undo.
    d = m + "/drafts"
    s.http("GET", d, who="mread")
    s.http("POST", d, who="mail", body={"mode": "new", "to": ["dev@orbit.test"], "subject": "No from"})
    s.http("POST", d, who="mail", body={"mode": "new", "from_address_id": "${addr}", "to": ["dev@orbit.test"],
                                        "subject": "Hello", "body_html": "<p>Hi <i>there</i></p>"},
           capture={"dr": "/id", "dr_v": "/version"})
    s.http("POST", d, who="mail", body={"mode": "new", "from_address_id": "${maddr}"})
    s.http("POST", d, who="mail", body={"mode": "sideways"})
    s.http("POST", d, who="mail", body={"to": ["a@b.example"]})
    s.http("POST", d, who="mail", body={"mode": "new", "to": ["not an address"]})
    s.http("POST", d, who="mail", body={"mode": "new", "thread_id": "bad"})
    s.http("POST", d, who="mail", body={"mode": "new", "from_address_id": MISSING})
    s.http("POST", d, who="mail", body={"mode": "reply", "thread_id": "${th}", "parent_message_id": "${msg}"},
           capture={"rd": "/id", "rd_v": "/version"})
    s.http("POST", d, who="mail", body={"mode": "reply_all", "thread_id": "${th}", "parent_message_id": "${msg}"})
    s.http("POST", d, who="mail", body={"mode": "reply", "thread_id": MISSING})
    s.http("POST", d, who="mmember", body={"mode": "reply", "thread_id": "${th}"})
    s.http("POST", d, who="mread", body={"mode": "new"})
    s.http("POST", d, who="mbot", body={"mode": "new"})
    s.http("GET", d, who="mread")
    s.http("GET", d + "?mailbox_id=${mb}", who="mread")
    s.http("GET", d + "?mailbox_id=" + MISSING, who="mread")
    s.http("GET", d, who="mmember")
    s.http("GET", d + "/${dr}", who="mread")
    s.http("GET", d + "/${dr}", who="mmember")
    s.http("GET", d + "/" + MISSING, who="mread")
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v}", "subject": "Hello again",
                                                    "cc": ["member@orbit.test"]}, capture={"dr_v2": "/version"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v}", "subject": "Stale"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"subject": "No version"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v2}", "mode": "forward"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v2}", "to": ["dev@orbit.test", "support@orbit.test"]},
           capture={"dr_v3": "/version"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v3}", "bcc": ["bad address"]},
           capture={"dr_v9": "/version"})
    s.http("PATCH", d + "/${dr}", who="mmember", body={"version": "${dr_v3}", "subject": "x"})
    f = d + "/${dr}/files"
    s.http("POST", f, who="mail", multipart=file_part(filename="notes.txt"), capture={"df": "/id"})
    s.http("POST", f + "?inline=true", who="mail", multipart=file_part(filename="not-image.txt"))
    s.http("POST", f + "?inline=true", who="mail",
           multipart=[{"name": "file", "filename": "dot.png", "content_type": "image/png", "binary": PNG}],
           capture={"di": "/id"})
    s.http("POST", f + "?inline=maybe", who="mail", multipart=file_part())
    s.http("POST", f, who="mail", multipart=file_part(name="other"))
    s.http("POST", f, who="mail", multipart=file_part() + file_part(filename="two.txt"))
    s.http("POST", f, who="mail", body={"file": "x"})
    s.http("POST", f, who="mread", multipart=file_part())
    s.http("POST", f, who="mmember", multipart=file_part())
    s.http("POST", d + "/" + MISSING + "/files", who="mail", multipart=file_part())
    s.http("PATCH", f + "/${df}", who="mail", body={"as_link": True})
    s.http("PATCH", f + "/${df}", who="mail", body={})
    s.http("PATCH", f + "/" + MISSING, who="mail", body={"as_link": True})
    s.http("PATCH", f + "/${df}", who="mmember", body={"as_link": False})
    s.http("DELETE", f + "/${di}", who="mmember")
    s.http("DELETE", f + "/${di}", who="mail")
    s.http("DELETE", f + "/${di}", who="mail")
    s.http("GET", d + "/${dr}", who="mread")
    s.http("POST", d + "/${dr}/check", who="mread")
    s.http("POST", d + "/" + MISSING + "/check", who="mread")
    s.http("POST", d + "/${dr}/check", who="tread")

    # Sends: a scheduled one (${sched}: about 30 days ahead, from the prep script), then one held for the undo
    # time; each is cancelled before it goes.
    send = d + "/${dr}/send"
    s.http("POST", send, who="mail", body={"scheduled_at": "2020-01-01T09:00:00Z"})
    s.http("POST", send, who="mail", body={"scheduled_at": "${sched}"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v9}", "bcc": []}, capture={"dr_v5": "/version"})
    s.http("POST", send, who="mail", body={"scheduled_at": "yesterday"})
    s.http("POST", send, who="mail", body={"scheduled_at": "${sched}", "extra": 1})
    s.http("POST", send, who="mread")
    s.http("POST", send, who="mmember")
    s.http("POST", send, who="mail", body={"scheduled_at": "${sched}"}, capture={"ob": "/outbound/id"})
    s.http("POST", send, who="mail", body={"scheduled_at": "${sched}"})
    s.http("PATCH", d + "/${dr}", who="mail", body={"version": "${dr_v5}", "subject": "While sending"})
    s.http("GET", m + "/outbound?view=scheduled", who="mread")
    s.http("GET", m + "/outbound?view=scheduled&mailbox_id=${mb}", who="mread")
    s.http("GET", m + "/outbound?view=outbox", who="mread")
    s.http("GET", m + "/outbound?view=later", who="mread")
    s.http("GET", m + "/outbound", who="mread")
    s.http("GET", m + "/outbound?view=scheduled", who="mmember")
    s.http("POST", m + "/outbound/${ob}/cancel", who="mmember")
    s.http("POST", m + "/outbound/${ob}/cancel", who="mread")
    s.http("POST", m + "/outbound/${ob}/cancel", who="mail", capture={"dr_v4": "/version"})
    s.http("POST", m + "/outbound/${ob}/cancel", who="mail")
    s.http("POST", m + "/outbound/" + MISSING + "/cancel", who="mail")
    s.http("POST", send, who="mail", text="  \n", capture={"ob2": "/outbound/id"})
    s.http("GET", m + "/outbound?view=outbox", who="mread")
    s.http("POST", m + "/outbound/${ob2}/cancel", who="mail")
    s.http("POST", send, who="mail", capture={"ob3": "/outbound/id"})
    s.http("POST", m + "/outbound/${ob3}/cancel", who="mail")
    s.http("DELETE", d + "/${rd}", who="mmember")
    s.http("DELETE", d + "/${rd}", who="mail")
    s.http("DELETE", d + "/${rd}", who="mail")
    s.http("DELETE", d + "/bad", who="mail")

    # Vacation replies: the owner of a personal mailbox; a shared one needs mail management.
    v = m + "/mailboxes/${mb}/vacation"
    s.http("GET", v, who="mread")
    s.http("PUT", v, who="mail", body={"enabled": True, "starts_at": "2026-12-20", "ends_at": "2027-01-04T08:00",
                                       "subject": "Away", "body_html": "<p>Back in January</p>",
                                       "contacts_only": True})
    s.http("PUT", v, who="mail", body={"enabled": True, "starts_at": "soon"})
    s.http("PUT", v, who="mail", body={"enabled": True, "starts_at": "2027-01-04", "ends_at": "2026-12-20"})
    s.http("PUT", v, who="mail", body={"subject": "No enabled"})
    s.http("PUT", v, who="mread", body={"enabled": False})
    s.http("GET", v, who="mread")
    s.http("GET", v, who="mmember")
    s.http("PUT", v, who="mmember", body={"enabled": False})
    s.http("GET", m + "/mailboxes/${shared}/vacation", who="mmember")
    s.http("PUT", m + "/mailboxes/${shared}/vacation", who="mmember", body={"enabled": True})
    s.http("PUT", m + "/mailboxes/${shared}/vacation", who="mail", body={"enabled": True, "body_html": "<p>Closed</p>"})
    s.http("GET", m + "/mailboxes/" + MISSING + "/vacation", who="mread")
    s.http("PUT", v, who="mail", body={"enabled": False})
    return s


def main():
    folder = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (docs(), databases(), files(), mail()):
        scenario.write(folder)


if __name__ == "__main__":
    main()
