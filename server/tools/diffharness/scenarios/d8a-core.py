#!/usr/bin/env python3
"""Writes d8a-core.json: the routes of public_api.rs itself (me, projects and their lists, members, tasks, task
comments, docs, chat, exports), the bearer authentication, the workspace check, scopes, input errors, pagination
and Idempotency-Key retries.

Base: d8a-core-prep.sh (sqlite or pg). Every step sends a bearer token unless it tests the authentication.

    python3 d8a-core.py DIR
"""
import json
import os
import re
import sys

BASE = "/api/public/v1"
WS = BASE + "/workspaces/${ws}"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row has
steps = []


def http(method, path, who="full", body=None, capture=None, header=None, text=None, raw_path=False):
    step = {"kind": "http", "method": method, "path": path if raw_path else WS + path}
    step["header"] = {"authorization": "Bearer ${tok_%s}" % who} if who else {}
    step["header"].update(header or {})
    if body is not None:
        encoded = json.dumps(body, ensure_ascii=False)
        numeric = re.sub(r'"(\$\{\w+_v\d*\})"', r"\1", encoded)
        if numeric == encoded:
            step["json"] = body
        else:
            text = numeric
    if text is not None:
        step["text"] = text
        step["header"].setdefault("content-type", "application/json")
    if capture:
        step["capture"] = capture
    steps.append(step)


# Authentication: no header, a bad token, a wrong scheme, two headers' worth in one, extra spaces.
http("GET", BASE + "/me", who=None, raw_path=True)
http("GET", BASE + "/me", who=None, header={"authorization": "Bearer orb_not-a-token"}, raw_path=True)
http("GET", BASE + "/me", who=None, header={"authorization": "Basic abc"}, raw_path=True)
http("GET", BASE + "/me", who=None, header={"authorization": "Bearer "}, raw_path=True)
http("GET", BASE + "/me", who=None, header={"authorization": "bearer  ${tok_full}"}, raw_path=True)
for who in ["full", "granted", "tread", "bot", "member", "chat", "export"]:
    http("GET", BASE + "/me", who=who, raw_path=True)
# The workspace in the path must be the token's.
for ws in [MISSING, "not-an-id"]:
    for path in ["tasks", "projects", "tasks/GEN-1", "docs"]:
        http("GET", BASE + "/workspaces/" + ws + "/" + path, raw_path=True)
http("GET", BASE + "/tasks", raw_path=True)
http("DELETE", "/projects", body={})

# Projects and their lists.
http("GET", "/projects", capture={"p1": "/items/0/id"})
http("GET", "/projects", who="granted")
http("GET", "/projects", who="dread")
http("GET", "/projects", who="bot")
http("POST", "/projects", body={"name": "API made", "key": "apim"}, capture={"pnew": "/id"})
http("POST", "/projects", body={"name": "API made", "key": "APIM"})
http("POST", "/projects", body={"name": "Bad key", "key": "a-b"})
http("POST", "/projects", body={"name": "  ", "key": "ok"})
http("POST", "/projects", body={"name": "Color", "key": "col", "color": "#ABCDEF"})
http("POST", "/projects", body={"name": "Color", "key": "col2", "color": "red"})
http("POST", "/projects", who="granted", body={"name": "Granted", "key": "grnt"})
http("POST", "/projects", who="tread", body={"name": "x"})
http("POST", "/projects", body={"name": "x", "key": "y", "extra": 1})
http("POST", "/projects", text="not json")
for name in ["Bug", "Feature"]:
    http("POST", "/projects/${p1}/labels", body={"name": name})
    http("POST", "/projects/${p1}/milestones", body={"name": name})
http("POST", "/projects/${p1}/cycles", body={})
http("POST", "/projects/${p1}/cycles", body={})
# Milestones and cycles are not paged: next_cursor is null and limit is ignored.
http("GET", "/projects/${p1}/cycles?limit=1")
http("GET", "/projects/${p1}/milestones?limit=1")
for path in ["statuses", "labels", "milestones", "cycles"]:
    http("GET", "/projects/${p1}/" + path)
    http("GET", "/projects/" + MISSING + "/" + path)
    http("GET", "/projects/not-an-id/" + path)
    http("GET", "/projects/${p1}/" + path, who="dread")
http("GET", "/projects/${p1}/statuses?limit=2", capture={"st1": "/items/0/id", "stc": "/next_cursor"})
http("GET", "/projects/${p1}/statuses?limit=2&cursor=${stc}")
http("GET", "/projects/${p1}/statuses?cursor=garbage")
http("GET", "/projects/${p1}/labels?limit=1", capture={"lbc": "/next_cursor"})
http("GET", "/projects/${p1}/labels?limit=1&cursor=${lbc}")
for q in ["limit=0", "limit=101", "limit=-1", "limit=abc", "limit=1&limit=2", "bogus=1"]:
    http("GET", "/members?" + q)
http("GET", "/members?limit=1", capture={"mc": "/next_cursor", "u1": "/items/0/user_id"})
http("GET", "/members?limit=1&cursor=${mc}")
http("GET", "/members?cursor=not-an-id")
http("GET", "/members", who="bot")

# Tasks: create, the import fields, read, filters, sorts and pages.
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "API task one",
                              "description": "**bold**", "priority": "high", "assignee_ids": ["${u1}"]},
     capture={"t1": "/id", "t1_ident": "/identifier", "t1_v": "/version"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "API task two",
                              "parent_task_id": "${t1_ident}", "due_at": "2026-12-24T12:00:00Z", "estimate": 3},
     capture={"t2": "/id", "t2_v": "/version"})
http("POST", "/tasks", who="bot", body={"project_id": "${p1}", "status_id": "${st1}", "title": "Bot task"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "  "})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "x", "priority": "huge"})
http("POST", "/tasks", body={"project_id": MISSING, "status_id": "${st1}", "title": "x"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": MISSING, "title": "x"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "x", "parent_task_id": "bad ref"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "x", "external_id": "ext-1"})
http("POST", "/tasks", body={"project_id": "${p1}", "status_id": "${st1}", "title": "x", "estimate": 5000})
http("POST", "/tasks", body={"status_id": "${st1}", "title": "x"})
http("POST", "/tasks", who="tread", body={})
http("GET", "/tasks/${t1_ident}")
http("GET", "/tasks/${t1}")
http("GET", "/tasks/" + "${t1_ident}".lower())
http("GET", "/tasks/GEN-99999")
http("GET", "/tasks/not_a_ref")
http("GET", "/tasks/${t1}", who="dread")
# A cursor hashes the filter, which holds the project ids, so paged lists name the seed project.
for q in ["", "?limit=2&project_id=${p1}", "?project_id=${p1}", "?project_id=" + MISSING, "?q=API%20task", "?status_id=${st1}",
          "?assignee_id=${u1}", "?assignee_id=none", "?assignee_id=bad", "?priority=high", "?priority=huge",
          "?milestone_id=none", "?milestone_id=bad", "?cycle_id=current", "?cycle_id=none", "?cycle_id=bad",
          "?due_before=2027-01-01", "?due_after=2026-12-01T00:00:00Z", "?due_before=tomorrow",
          "?has_due_date=true", "?has_due_date=false", "?has_due_date=maybe", "?parent_task_id=${t1_ident}",
          "?parent_task_id=GEN-99999", "?sort=priority", "?sort=priority&order=asc", "?sort=title&order=asc",
          "?sort=due_date", "?sort=estimate", "?sort=updated_at", "?sort=nope", "?order=sideways",
          "?view_id=" + MISSING, "?cursor=garbage", "?limit=0"]:
        http("GET", "/tasks" + q)
http("GET", "/tasks?limit=1&project_id=${p1}", capture={"tc": "/next_cursor"})
http("GET", "/tasks?limit=1&project_id=${p1}&cursor=${tc}")
http("GET", "/tasks?limit=1&cursor=${tc}")
http("GET", "/tasks", who="granted")
http("GET", "/tasks", who="bot")

# Idempotency-Key.
create = {"project_id": "${p1}", "status_id": "${st1}", "title": "Idempotent"}
key = {"idempotency-key": "d8a-retry-1"}
http("POST", "/tasks", body=create, header=key, capture={"ti": "/identifier"})
http("POST", "/tasks", text=json.dumps({"title": "Idempotent", "status_id": "${st1}", "project_id": "${p1}"},
                                       indent=1), header=key)
http("POST", "/tasks", body=dict(create, title="Changed"), header=key)
http("POST", "/tasks/${ti}/comments", body={"body": "Same key"}, header=key)
http("POST", "/tasks", who="twrite", body=create, header=key)
http("POST", "/tasks", body=dict(create, title="  "), header={"idempotency-key": "d8a-bad"})
http("POST", "/tasks", body=dict(create, title="Fixed"), header={"idempotency-key": "d8a-bad"})
http("POST", "/tasks", body=create, header={"idempotency-key": ""})
http("POST", "/tasks", body=create, header={"idempotency-key": "a b"})
http("POST", "/tasks", body=create, header={"idempotency-key": "x" * 256})
http("POST", "/tasks", who="tread", body=create, header=key)
http("GET", "/tasks?limit=1&project_id=${p1}", header=key)
http("POST", "/tasks/${ti}/comments", body={"body": "Once"}, header={"idempotency-key": "d8a-c1"})
http("POST", "/tasks/${ti}/comments", body={"body": "Once"}, header={"idempotency-key": "d8a-c1"})
http("POST", "/tasks", body=create, header={"idempotency-key": "d8a-ws"}, raw_path=False)
http("POST", BASE + "/workspaces/" + MISSING + "/tasks", body=create, header={"idempotency-key": "d8a-ws2"},
     raw_path=True)

# Updates and deletes.
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": "${t1_v}", "title": "API task one renamed",
                                           "due_start_at": "2026-12-20T00:00:00Z", "due_at": "2026-12-22T00:00:00Z",
                                           "label_ids": [], "estimate": 8},
     capture={"t1_v": "/version"})
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": 1, "title": "stale"})
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": "${t1_v}", "due_start_at": None, "due_at": None,
                                           "estimate": None, "milestone_id": None, "cycle_id": None},
     capture={"t1_v": "/version"})
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": "${t1_v}", "priority": "nope"})
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": "${t1_v}",
                                           "recurrence": {"frequency": "weekly", "interval": 1, "weekdays": ["mon"],
                                                          "base": "due_date"}},
     capture={"t1_v": "/version"})
http("PATCH", "/tasks/${t1_ident}", body={"expected_version": "${t1_v}", "recurrence": None},
     capture={"t1_v": "/version"})
http("GET", "/tasks/${t2}", capture={"t2_v": "/version"})
http("PATCH", "/tasks/${t2}", body={"expected_version": "${t2_v}", "parent_task_id": None},
     capture={"t2_v": "/version"})
http("PATCH", "/tasks/${t2}", body={"expected_version": "${t2_v}", "duplicate_of_id": "${t1_ident}"},
     capture={"t2_v": "/version"})
http("PATCH", "/tasks/${t2}", body={"expected_version": "${t2_v}", "duplicate_of_id": None},
     capture={"t2_v": "/version"})
http("PATCH", "/tasks/${t2}", body={"expected_version": "${t2_v}", "parent_task_id": "${t2}"})
http("PATCH", "/tasks/${t2}", body={"title": "no version"})
http("DELETE", "/tasks/${t2}?expected_version=1")
http("DELETE", "/tasks/${t2}")
http("DELETE", "/tasks/${t2}?expected_version=${t2_v}&permanent=maybe")
http("DELETE", "/tasks/${t2}?expected_version=${t2_v}", who="member")
http("DELETE", "/tasks/${t2}?expected_version=${t2_v}&permanent=true", who="member")
http("DELETE", "/tasks/${t2}?expected_version=${t2_v}")
http("GET", "/tasks/${t2}")

# Comments.
http("GET", "/tasks/${t1_ident}/comments")
http("POST", "/tasks/${t1_ident}/comments", body={"body": "First comment"}, capture={"c1": "/id"})
http("POST", "/tasks/${t1_ident}/comments", body={"body": "A reply", "parent_id": "${c1}"})
http("POST", "/tasks/${t1_ident}/comments", body={"body": "Mention", "mentioned_user_ids": ["${u1}"]})
http("POST", "/tasks/${t1_ident}/comments", who="bot", body={"body": "Bot comment"})
http("POST", "/tasks/${t1_ident}/comments", who="bot", body={"body": "Bot mention", "mentioned_user_ids": ["${u1}"]})
http("POST", "/tasks/${t1_ident}/comments", body={"body": "   "})
http("POST", "/tasks/${t1_ident}/comments", body={"body": "x", "author_name": "Someone"})
http("POST", "/tasks/${t1_ident}/comments", body={"body": "x", "parent_id": MISSING})
http("GET", "/tasks/${t1_ident}/comments?limit=2", capture={"cc": "/next_cursor"})
http("GET", "/tasks/${t1_ident}/comments?limit=2&cursor=${cc}")
http("GET", "/tasks/${t1_ident}/comments?cursor=garbage")
http("GET", "/tasks/GEN-99999/comments")

# Docs.
http("GET", "/docs")
http("GET", "/docs?project_id=${p1}")
http("GET", "/docs?project_id=" + MISSING)
http("GET", "/docs", who="tread")
http("GET", "/docs", who="bot")
http("POST", "/docs", body={"title": "API doc", "icon": "📄",
                             "markdown": "# Heading\n\nSome **text** and a [link](https://example.com).\n\n- one\n- two"},
     capture={"d1": "/id", "d1_v": "/version"})
http("POST", "/docs", body={"title": "Child", "parent_id": "${d1}", "markdown": "child"},
     capture={"d2": "/id", "d2_v": "/version"})
http("POST", "/docs", body={"title": "Private", "private": True}, capture={"d3": "/id", "d3_v": "/version"})
http("POST", "/docs", body={"title": "x", "teamspace_id": MISSING})
http("POST", "/docs", body={"title": "x" * 501})
http("POST", "/docs", who="dread", body={"title": "x"})
http("POST", "/docs", who="bot", body={"title": "x"})
http("GET", "/docs/${d1}")
http("GET", "/docs/" + MISSING)
http("GET", "/docs/not-an-id")
http("PATCH", "/docs/${d1}", body={"expected_version": "${d1_v}", "title": "API doc renamed", "icon": None},
     capture={"d1_v": "/version"})
http("PATCH", "/docs/${d1}", body={"expected_version": "${d1_v}",
                                    "markdown": "# Heading\n\nNew **text**.\n\n- one\n- two\n- three"},
     capture={"d1_v": "/version"})
http("PATCH", "/docs/${d1}", body={"expected_version": 1, "title": "stale"})
http("PATCH", "/docs/${d1}", body={"expected_version": "${d1_v}"}, capture={"d1_v": "/version"})
http("PATCH", "/docs/${d1}", body={"title": "no version"})
http("GET", "/docs/${d1}/versions")
http("GET", "/docs/${d1}/versions?limit=1", capture={"dv": "/items/0/id"})
http("GET", "/docs/${d1}/versions?cursor=garbage")
http("GET", "/docs/${d1}/versions/${dv}")
http("GET", "/docs/${d1}/versions/" + MISSING)
http("GET", "/docs/${d2}", capture={"d2_v": "/version"})
http("POST", "/docs/${d2}/move", body={"expected_version": "${d2_v}", "parent_id": None, "dry_run": True})
http("POST", "/docs/${d2}/move", body={"expected_version": "${d2_v}", "parent_id": None}, capture={"d2_v": "/version"})
http("POST", "/docs/${d2}/move", body={"expected_version": "${d2_v}", "parent_id": "${d1}", "position": 0},
     capture={"d2_v": "/version"})
http("POST", "/docs/${d2}/move", body={"expected_version": "${d2_v}"})
http("POST", "/docs/${d2}/move", body={"expected_version": 1, "parent_id": None})
http("POST", "/docs/${d2}/move", body={"expected_version": "${d2_v}", "parent_id": "${d2}"})
http("GET", "/docs/${d1}", capture={"d1_v": "/version"})
http("DELETE", "/docs/${d1}?expected_version=1")
http("DELETE", "/docs/${d1}")
http("DELETE", "/docs/${d1}?expected_version=${d1_v}")
http("GET", "/docs/${d1}")
http("GET", "/docs/${d3}", who="member")

# Chat.
http("GET", "/chat/conversations", who="chat", capture={"conv": "/items/0/id"})
http("GET", "/chat/conversations", who="full")
http("GET", "/chat/conversations/${conv}/messages", who="chat", capture={"msg": "/items/0/id"})
http("GET", "/chat/conversations/${conv}/messages?limit=1", who="chat")
http("GET", "/chat/conversations/${conv}/messages?limit=0", who="chat")
http("GET", "/chat/conversations/${conv}/messages?before=${msg}", who="chat")
http("GET", "/chat/conversations/" + MISSING + "/messages", who="chat")
http("GET", "/chat/conversations/bad/messages", who="chat")
http("GET", "/chat/threads/${msg}", who="chat")
http("GET", "/chat/threads/" + MISSING, who="chat")
http("GET", "/chat/search?q=hello", who="chat")
http("GET", "/chat/search", who="chat")
http("GET", "/chat/search?q=" + "x" * 501, who="chat")
http("GET", "/chat/search?has_file=true", who="chat")
http("GET", "/chat/search?q=a&cursor=bad", who="chat")

# Exports.
http("POST", BASE + "/exports", who="full", body={"mode": "full"}, raw_path=True)
http("POST", BASE + "/exports", who="export", text="nope", raw_path=True)
http("POST", BASE + "/exports", who="export", body={"mode": "other"}, raw_path=True)
http("POST", BASE + "/exports", who="export", body={"mode": "personal"}, raw_path=True)
http("POST", BASE + "/exports", who="personal", body={"mode": "full"}, raw_path=True)
http("GET", BASE + "/exports/" + MISSING, who="export", raw_path=True)
http("GET", BASE + "/exports/not-an-id", who="export", raw_path=True)
http("GET", BASE + "/exports/" + MISSING + "/download", who="export", raw_path=True)
http("GET", BASE + "/exports/" + MISSING, who="full", raw_path=True)

out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(__file__), "d8a-core.json")
with open(out, "w") as f:
    json.dump({"version": 1, "name": "d8a-core", "origin": "http://127.0.0.1:8888", "vars": {}, "steps": steps}, f,
              indent=1, ensure_ascii=False)
    f.write("\n")
print(out, len(steps), "steps")
