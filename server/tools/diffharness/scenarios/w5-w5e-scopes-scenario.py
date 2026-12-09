#!/usr/bin/env python3
"""Writes w5-w5e-scopes.json: every route of the public API (/api/public/v1) with API tokens that lack the scope, are
limited to other projects, are read-only, or belong to a member, so that the 403 and 404 answers can be compared.

    python3 w5-w5e-scopes-scenario.py [DIR]    # writes DIR/w5-w5e-scopes.json

Base: d8b-mcp-prep.sh or w5-w5e-prep.sh (sqlite or pg); pass the --var values it prints. The routes come from
apps/server/src/public_api.rs and apps/server/src/public_api/*.rs. A token that could change the shared data (it has
the scope for the route and all projects) is left out of the write routes: d8a-* covers those.
"""
import json
import os
import sys

ROUTES = [
    ('/projects', 'get/post'),
    ('/projects/{project_id}', 'patch'),
    ('/projects/{project_id}/statuses', 'get/post'),
    ('/projects/{project_id}/statuses/{status_id}', 'patch/delete'),
    ('/projects/{project_id}/labels', 'get/post'),
    ('/projects/{project_id}/labels/{label_id}', 'patch/delete'),
    ('/projects/{project_id}/milestones', 'get/post'),
    ('/projects/{project_id}/milestones/{milestone_id}', 'patch/delete'),
    ('/projects/{project_id}/cycles', 'get/post'),
    ('/projects/{project_id}/cycles/{cycle_id}', 'patch/delete'),
    ('/members', 'get'),
    ('/teamspaces', 'get'),
    ('/tasks', 'get/post'),
    ('/tasks/{task}', 'get/patch/delete'),
    ('/tasks/trash', 'get'),
    ('/tasks/trash/{task}', 'get'),
    ('/tasks/{task}/restore', 'post'),
    ('/tasks/{task}/comments', 'get/post'),
    ('/tasks/{task}/comments/{comment_id}', 'patch/delete'),
    ('/tasks/{task}/time-entries', 'get/post'),
    ('/time-entries/{entry_id}', 'patch/delete'),
    ('/tasks/{task}/activity', 'get'),
    ('/tasks/{task}/relations', 'get/post'),
    ('/tasks/{task}/relations/{relation_id}', 'delete'),
    ('/docs', 'get/post'),
    ('/docs/trash', 'get'),
    ('/docs/{page_id}/restore', 'post'),
    ('/docs/{page_id}/comments', 'get/post'),
    ('/docs/{page_id}', 'get/patch/delete'),
    ('/docs/{page_id}/move', 'post'),
    ('/docs/{page_id}/versions', 'get'),
    ('/docs/{page_id}/versions/{version_id}', 'get'),
    ('/docs/{page_id}/database', 'get'),
    ('/docs/{page_id}/database/query', 'post'),
    ('/docs/{page_id}/database/properties', 'post'),
    ('/docs/{page_id}/database/properties/{property}', 'patch/delete'),
    ('/docs/{page_id}/rows', 'post'),
    ('/docs/{page_id}/rows/trash', 'post'),
    ('/docs/{page_id}/rows/{row_id}', 'patch'),
    ('/databases', 'post'),
    ('/docs/{page_id}/database/views', 'get/post'),
    ('/docs/{page_id}/database/views/{view_id}', 'get/patch/delete'),
    ('/docs/{page_id}/database/links', 'post'),
    ('/docs/{page_id}/database/links/{link_id}', 'delete'),
    ('/chat/conversations', 'get'),
    ('/chat/conversations/{conversation_id}/messages', 'get'),
    ('/chat/threads/{message_id}', 'get'),
    ('/chat/search', 'get'),
    ('/me', 'get'),
    ('/exports', 'post'),
    ('/exports/{export_id}', 'get'),
    ('/exports/{export_id}/download', 'get'),
    ('/docs/{page_id}/rows/{row_id}/move', 'post'),
    ('/docs/{page_id}/database/templates', 'post'),
    ('/docs/{page_id}/database/templates/{template_id}', 'patch/delete'),
    ('/docs/{page_id}/database/formula/preview', 'post'),
    ('/docs/search', 'get'),
    ('/docs/recent', 'get'),
    ('/docs/favorites', 'get'),
    ('/docs/{page_id}/favorite', 'put/delete'),
    ('/docs/favorites/{page_id}/move', 'post'),
    ('/docs/{page_id}/descendants', 'get'),
    ('/docs/{page_id}/duplicate', 'post'),
    ('/docs/{page_id}/lock', 'post'),
    ('/docs/{page_id}/versions/{version_id}/restore', 'post'),
    ('/docs/{page_id}/permanent', 'delete'),
    ('/docs/trash/empty', 'post'),
    ('/teamspaces', 'post'),
    ('/teamspaces/{teamspace_id}', 'patch/delete'),
    ('/teamspaces/{teamspace_id}/move', 'post'),
    ('/docs/{page_id}/threads/{thread_id}/comments/{comment_id}', 'patch/delete'),
    ('/docs/{page_id}/threads/{thread_id}/resolve', 'post'),
    ('/docs/{page_id}/threads/{thread_id}/reopen', 'post'),
    ('/docs/{page_id}/threads/{thread_id}', 'delete'),
    ('/task-fields', 'get/post'),
    ('/task-fields/{field_id}', 'patch/delete'),
    ('/projects/{project_id}/fields', 'get/put'),
    ('/tasks/{task}/fields', 'get'),
    ('/tasks/{task}/fields/{field_id}', 'put'),
    ('/tasks/{task}/attachments', 'get/post'),
    ('/tasks/{task}/attachments/{attachment_id}', 'delete'),
    ('/tasks/{task}/attachments/{attachment_id}/download', 'get'),
    ('/tasks/{task}/comments/{comment_id}/attachments', 'get/post'),
    ('/tasks/{task}/comments/{comment_id}/attachments/{attachment_id}', 'delete'),
    ('/tasks/{task}/comments/{comment_id}/attachments/{attachment_id}/download', 'get'),
    ('/docs/{page_id}/files', 'post'),
    ('/docs/{page_id}/files/{file_id}', 'get'),
    ('/mail/mailboxes', 'get'),
    ('/mail/mailboxes/{mailbox_id}/vacation', 'get/put'),
    ('/mail/threads', 'get'),
    ('/mail/threads/bulk', 'post'),
    ('/mail/threads/{thread_id}', 'get/patch'),
    ('/mail/search', 'get'),
    ('/mail/counts', 'get'),
    ('/mail/attachments/{attachment_id}', 'get'),
    ('/mail/drafts', 'get/post'),
    ('/mail/drafts/{draft_id}', 'get/patch/delete'),
    ('/mail/drafts/{draft_id}/check', 'post'),
    ('/mail/drafts/{draft_id}/send', 'post'),
    ('/mail/drafts/{draft_id}/files/{file_id}', 'patch/delete'),
    ('/mail/outbound', 'get'),
    ('/mail/outbound/{outbound_id}/cancel', 'post'),
    ('/mail/labels', 'get/post'),
    ('/mail/labels/{label_id}', 'patch/delete'),
    ('/mail/contacts', 'get'),
    ('/mail/from-addresses', 'get'),
    ('/mail/signatures/{address_id}', 'get/put/delete'),
    ('/mail/snippets', 'get/post'),
    ('/mail/snippets/{snippet_id}', 'patch/delete'),
    ('/mail/settings', 'get/put'),
    ('/notifications', 'get'),
    ('/notifications/read-all', 'post'),
    ('/notifications/{notification_id}/read', 'post'),
    ('/tasks/bulk', 'post'),
    ('/tasks/reorder', 'post'),
    ('/tasks/trash/empty', 'post'),
    ('/tasks/{task}/github-links', 'get'),
    ('/projects/trash', 'get'),
    ('/projects/trash/{project_id}', 'get'),
    ('/projects/{project_id}', 'delete'),
    ('/projects/{project_id}/restore', 'post'),
    ('/projects/{project_id}/permanent', 'delete'),
    ('/projects/{project_id}/members', 'get/post'),
    ('/projects/{project_id}/members/{user_id}', 'delete'),
    ('/projects/{project_id}/statuses/reorder', 'post'),
    ('/projects/{project_id}/milestones/reorder', 'post'),
    ('/projects/{project_id}/cycles/{cycle_id}/move-unfinished', 'post'),
    ('/views', 'get/post'),
    ('/views/{view_id}', 'get/patch/delete'),
    ('/views/{view_id}/favorite', 'put/delete'),
    ('/view-favorites/order', 'put'),
    ('/webhooks', 'get/post'),
    ('/webhooks/{webhook_id}', 'get/patch/delete'),
    ('/webhooks/{webhook_id}/rotate-secret', 'post'),
    ('/webhooks/{webhook_id}/deliveries', 'get'),
    ('/webhooks/{webhook_id}/deliveries/{delivery_id}/retry', 'post'),
]

BASE = "/api/public/v1/workspaces/${ws}"
WS = "/api/v1/workspaces/${ws}"
D = "01a23dc1-0000-7000-8000-00000005e0ff"
STEPS = []


def step(name, method, path, tok=None, body=None, text=None, capture=None, header=None):
    s = {"kind": "http", "name": name, "method": method, "path": path, "header": {}}
    if tok:
        s["header"]["authorization"] = "Bearer " + tok
    if header:
        s["header"].update(header)
    if body is not None:
        s["json"] = body
    if text is not None:
        s["text"] = text
    if capture:
        s["capture"] = capture
    STEPS.append(s)


FULL = "orb_d8b_full"
VIEW_STATE = {"filter": {"op": "and", "children": [{"field": "project", "operator": "is", "value": ["${pB}"]}]},
              "display": {"layout": "board", "group_by": "status", "sub_group_by": "none", "order_by": "manual",
                          "order_direction": "asc", "properties": ["id", "status"], "show_completed": "all",
                          "show_empty_groups": False}}
# Tokens: key -> (bearer, family write powers over all projects (can change shared data), limited to some projects)
TOKENS = {
    "read": ("orb_d8b_read", set(), True),
    "docs": ("orb_d8b_docs", set(), True),
    "mailread": ("orb_d8b_mailread", set(), False),
    "svc": ("orb_d8b_svc", {"tasks"}, False),
    "import": ("orb_d8b_import", {"tasks"}, False),
    "mailsvc": ("orb_d8b_mailsvc", {"mail"}, False),
    "seedmember": ("orb_d8b_seedmember", {"mail"}, False),
    "memberfull": ("orb_d8b_memberfull", {"tasks", "docs", "mail", "chat", "webhooks", "exports"}, False),
    "tw": ("${tk_tw}", set(), True),
    "tra": ("${tk_tra}", set(), False),
    "dw": ("${tk_dw}", {"docs"}, False),
    "ch": ("${tk_ch}", set(), False),
    "whk": ("${tk_whk}", {"webhooks"}, False),
    "exp": ("${tk_exp}", {"exports"}, False),
    "mwr": ("${tk_mwr}", {"mail"}, False),
}
NEW_TOKENS = {
    "tw": {"name": "w5e tw", "scopes": ["tasks:read", "tasks:write"], "project_ids": ["${pC}"]},
    "tra": {"name": "w5e tra", "scopes": ["tasks:read"], "all_projects": True},
    "dw": {"name": "w5e dw", "scopes": ["docs:write"]},
    "ch": {"name": "w5e ch", "scopes": ["chat:read"]},
    "whk": {"name": "w5e whk", "scopes": ["webhooks:manage"]},
    "exp": {"name": "w5e exp", "scopes": ["workspace:export"]},
    "mwr": {"name": "w5e mwr", "scopes": ["mail:write"]},
}
ADMINISH = {("/projects/{project_id}", "delete"), ("/projects/{project_id}/permanent", "delete"),
            ("/projects/{project_id}/restore", "post"), ("/projects/{project_id}/members", "post"),
            ("/projects/{project_id}/members/{user_id}", "delete"), ("/projects/{project_id}", "patch"), ("/projects", "post"),
            ("/teamspaces", "post"), ("/teamspaces/{teamspace_id}", "patch"), ("/teamspaces/{teamspace_id}", "delete"),
            ("/teamspaces/{teamspace_id}/move", "post"), ("/task-fields", "post"), ("/task-fields/{field_id}", "patch"),
            ("/task-fields/{field_id}", "delete"), ("/tasks/trash/empty", "post"), ("/docs/trash/empty", "post"),
            ("/exports", "post")}


def family(route):
    first = route.strip("/").split("/")[0]
    if first in ("docs", "databases", "teamspaces"):
        return "docs"
    return {"chat": "chat", "mail": "mail", "webhooks": "webhooks", "exports": "exports", "me": "me"}.get(first, "tasks")


# Setup with the full token.
def setup(name, method, path, body=None, capture=None):
    step(name, method, BASE + path, tok=FULL, body=body, capture=capture)


setup("create project B", "POST", "/projects", {"name": "Scope B", "key": "SCB"}, {"pB": "/id"})
setup("create project C", "POST", "/projects", {"name": "Scope C", "key": "SCC"}, {"pC": "/id"})
setup("statuses A", "GET", "/projects/${project}/statuses", capture={"stA": "/items/0/id"})
setup("statuses B", "GET", "/projects/${pB}/statuses", capture={"stB": "/items/0/id"})
setup("statuses C", "GET", "/projects/${pC}/statuses", capture={"stC": "/items/0/id"})
setup("label B", "POST", "/projects/${pB}/labels", {"name": "Lb"}, {"labB": "/id"})
setup("milestone B", "POST", "/projects/${pB}/milestones", {"name": "Mb"}, {"msB": "/id"})
setup("cycle B", "POST", "/projects/${pB}/cycles", {}, {"cyB": "/id"})
setup("task A", "POST", "/tasks", {"project_id": "${project}", "status_id": "${stA}", "title": "Scope A"}, {"tA": "/id"})
setup("task B", "POST", "/tasks", {"project_id": "${pB}", "status_id": "${stB}", "title": "Scope B"}, {"tB": "/id"})
setup("task C", "POST", "/tasks", {"project_id": "${pC}", "status_id": "${stC}", "title": "Scope C"}, {"tC": "/id"})
setup("comment B", "POST", "/tasks/${tB}/comments", {"body": "On B"}, {"cmB": "/id"})
setup("relation A to B", "POST", "/tasks/${tA}/relations", {"type": "blocks", "task_id": "${tB}"}, {"relB": "/id"})
setup("doc", "POST", "/docs", {"title": "Scope doc", "markdown": "text"}, {"doc": "/id"})
setup("database", "POST", "/databases", {"title": "Scope db", "properties": [{"name": "Note", "type": "text"}]}, {"db": "/id"})
setup("row", "POST", "/docs/${db}/rows", {"title": "r1", "values": {}}, {"row": "/id"})
setup("members", "GET", "/members", capture={"me": "/items/0/user_id"})
setup("conversations", "GET", "/chat/conversations", capture={"conv": "/items/0/id"})
setup("messages", "GET", "/chat/conversations/${conv}/messages", capture={"msg": "/items/0/id"})
setup("mailboxes", "GET", "/mail/mailboxes", capture={"mb": "/items/0/id"})
setup("threads", "GET", "/mail/threads?mailbox_id=${mb}", capture={"th": "/items/0/id"})
setup("notifications", "GET", "/notifications", capture={"nid": "/items/0/id"})
setup("task field", "POST", "/task-fields", {"name": "Size", "kind": "number"}, {"fieldF": "/id"})
setup("project fields B", "PUT", "/projects/${pB}/fields", {"field_ids": ["${fieldF}"]})
setup("task view", "POST", "/views", {"name": "Scope view", "visibility": "personal", "state": VIEW_STATE}, {"viewV": "/id"})
for key, body in NEW_TOKENS.items():
    step("new token " + key, "POST", WS + "/api-tokens", tok="${tok_owner}", body=body, capture={"tk_" + key: "/token"})


def fill(route, variant, verb):
    sub = {"{project_id}": "${project}" if variant == "A" else "${pB}", "{task}": "${tA}" if variant == "A" else "${tB}",
           "{status_id}": "${stB}", "{label_id}": D if route.startswith("/mail") else "${labB}", "{milestone_id}": "${msB}",
           "{cycle_id}": "${cyB}", "{comment_id}": "${cmB}", "{entry_id}": D, "{relation_id}": "${relB}",
           "{row_id}": "${row}", "{user_id}": "${me}", "{conversation_id}": "${conv}", "{message_id}": "${msg}",
           "{mailbox_id}": "${mb}", "{thread_id}": "${th}", "{notification_id}": "${nid}", "{field_id}": "${fieldF}"}
    if route.startswith("/views") or route.startswith("/view-favorites"):
        sub["{view_id}"] = "${viewV}"
    if route.startswith("/docs/") and ("/database" in route or "/rows" in route):
        sub["{page_id}"] = "${db}"
    else:
        sub["{page_id}"] = "${doc}"
    path = route
    for k, v in sub.items():
        path = path.replace(k, v)
    import re
    path = re.sub(r"(?<!\$)\{[a-z_]+\}", D, path)
    return path


def body_for(route, verb, variant):
    if verb in ("get", "delete"):
        return None
    project = "${project}" if variant == "A" else "${pB}"
    st = "${stA}" if variant == "A" else "${stB}"
    key = (route, verb)
    table = {
        ("/projects", "post"): {"name": "Nope", "key": "NOPE"},
        ("/tasks", "post"): {"project_id": project, "status_id": st, "title": "Denied"},
        ("/tasks/{task}", "patch"): {"title": "Denied"},
        ("/tasks/{task}/comments", "post"): {"body": "Denied"},
        ("/tasks/{task}/time-entries", "post"): {"minutes": 5},
        ("/tasks/{task}/relations", "post"): {"type": "related", "task_id": "${tC}"},
        ("/projects/{project_id}/statuses", "post"): {"name": "Denied", "category": "started"},
        ("/projects/{project_id}/labels", "post"): {"name": "Denied"},
        ("/projects/{project_id}/milestones", "post"): {"name": "Denied"},
        ("/projects/{project_id}/cycles", "post"): {},
        ("/projects/{project_id}", "patch"): {"name": "Denied"},
        ("/projects/{project_id}/members", "post"): {"user_id": "${me}"},
        ("/docs", "post"): {"title": "Denied"},
        ("/docs/{page_id}", "patch"): {"title": "Denied"},
        ("/docs/{page_id}/comments", "post"): {"body": "Denied"},
        ("/databases", "post"): {"title": "Denied", "properties": []},
        ("/docs/{page_id}/rows", "post"): {"title": "Denied", "values": {}},
        ("/teamspaces", "post"): {"name": "Denied"},
        ("/task-fields", "post"): {"name": "Denied", "kind": "number"},
        ("/views", "post"): {"name": "Denied", "visibility": "personal", "state": VIEW_STATE},
        ("/webhooks", "post"): {"url": "https://example.com/hook", "events": ["task.created"]},
        ("/exports", "post"): {},
        ("/mail/labels", "post"): {"name": "Denied", "color": "#AABBCC"},
        ("/mail/snippets", "post"): {"name": "Denied", "body_html": "<p>x</p>"},
        ("/mail/drafts", "post"): {"mode": "new", "to": ["a@example.com"], "subject": "Denied", "body_html": "<p>x</p>"},
        ("/tasks/bulk", "post"): {"updates": []},
        ("/tasks/reorder", "post"): {"items": []},
    }
    return table.get(key, {})


ORDER = ["get", "post", "put", "patch", "delete"]
listing = []
for route, verbs in ROUTES:
    for verb in verbs.split("/"):
        listing.append((ORDER.index(verb), route, verb))
listing.sort(key=lambda x: (x[0], x[1]))
for _, route, verb in listing:
    fam = family(route)
    has_project = "{project_id}" in route or "{task}" in route
    for key, (bearer, mut, limited) in TOKENS.items():
        if verb != "get" and fam in mut and not ((route, verb) in ADMINISH and key == "memberfull"):
            continue
        if verb != "get" and key == "memberfull" and (route, verb) not in ADMINISH:
            continue
        for variant in (["A", "B"] if has_project and limited else ["B"]):
            step("%s %s as %s%s" % (verb.upper(), route, key, " (project %s)" % variant if has_project else ""), verb.upper(),
                 BASE + fill(route, variant, verb), tok=bearer, body=body_for(route, verb, variant))

# The token limited to project C works there.
TW = TOKENS["tw"][0]
step("tw list projects", "GET", BASE + "/projects", tok=TW)
step("tw list tasks", "GET", BASE + "/tasks", tok=TW)
step("tw list tasks of project B", "GET", BASE + "/tasks?project_id=${pB}", tok=TW)
step("tw get task C", "GET", BASE + "/tasks/${tC}", tok=TW, capture={})
step("tw create task C", "POST", BASE + "/tasks", tok=TW, body={"project_id": "${pC}", "status_id": "${stC}", "title": "By tw"}, capture={"tCw": "/id"})
step("tw create task in B", "POST", BASE + "/tasks", tok=TW, body={"project_id": "${pB}", "status_id": "${stB}", "title": "By tw"})
step("tw create task in C with a status of B", "POST", BASE + "/tasks", tok=TW, body={"project_id": "${pC}", "status_id": "${stB}", "title": "By tw"})
step("tw comment on C", "POST", BASE + "/tasks/${tCw}/comments", tok=TW, body={"body": "Fine"})
step("tw relation C to B", "POST", BASE + "/tasks/${tCw}/relations", tok=TW, body={"type": "related", "task_id": "${tB}"})
step("tw relation C to A", "POST", BASE + "/tasks/${tCw}/relations", tok=TW, body={"type": "blocks", "task_id": "${tA}"})
step("tw label in C", "POST", BASE + "/projects/${pC}/labels", tok=TW, body={"name": "Mine"})
step("tw create project", "POST", BASE + "/projects", tok=TW, body={"name": "Nope", "key": "NOPE"})
step("tw members", "GET", BASE + "/members", tok=TW)
step("tw bulk with a task of B", "POST", BASE + "/tasks/bulk", tok=TW, body={"updates": [{"task_id": "${tB}", "expected_version": 1, "title": "x"}]})
step("tw reorder with a task of B", "POST", BASE + "/tasks/reorder", tok=TW, body={"items": [{"id": "${tB}", "expected_version": 1, "position": 1}]})
step("tw delete task C", "DELETE", BASE + "/tasks/${tCw}", tok=TW)
step("tw trash", "GET", BASE + "/tasks/trash", tok=TW)
step("tw project trash", "GET", BASE + "/projects/trash", tok=TW)
step("tw notifications", "GET", BASE + "/notifications", tok=TW)
step("tw views", "GET", BASE + "/views", tok=TW)
step("tw me", "GET", "/api/public/v1/me", tok=TW)

# Authentication samples.
for name, bearer in [("no token", None), ("unknown token", "orb_nope"), ("expired token", "orb_d8b_expired"),
                     ("session token", "${tok_owner}"), ("empty bearer", ""), ("oauth-looking token", "orbit-mcp-a-nope")]:
    for route in ["/me", BASE + "/projects", BASE + "/tasks"]:
        path = route if route.startswith("/api") else "/api/public/v1" + route
        step("%s on %s" % (name, route.replace(BASE, "")), "GET", path, tok=bearer if bearer is not None else None,
             header={"authorization": "Bearer "} if bearer == "" else None)
step("write with no token", "POST", BASE + "/tasks", body={"project_id": "${project}", "status_id": "${stA}", "title": "x"})
step("other workspace id", "GET", "/api/public/v1/workspaces/${other_ws}/projects", tok=FULL)
step("other workspace id, tasks", "GET", "/api/public/v1/workspaces/${other_ws}/tasks", tok=FULL)
step("bad workspace id", "GET", "/api/public/v1/workspaces/nope/projects", tok=FULL)
step("other workspace write", "POST", "/api/public/v1/workspaces/${other_ws}/tasks", tok=FULL, body={})
step("project of another workspace", "GET", BASE + "/projects/${other_project}/statuses", tok=FULL)
step("task of another workspace", "GET", BASE + "/tasks/${other_project}", tok=FULL)

# The scope check after a token loses its project.
step("delete project C", "DELETE", BASE + "/projects/${pC}", tok=FULL)
step("tw after project C is gone", "GET", BASE + "/tasks", tok=TW)
step("tw me after project C is gone", "GET", "/api/public/v1/me", tok=TW)
step("tw projects after project C is gone", "GET", BASE + "/projects", tok=TW)

out = os.path.join(sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__)), "w5-w5e-scopes.json")
with open(out, "w") as f:
    json.dump({"version": 1, "name": "w5-w5e-scopes",
               "description": "Public API routes with tokens that lack the scope or the project. Written by w5-w5e-scopes-scenario.py.",
               "origin": "http://127.0.0.1:8888", "vars": {}, "steps": STEPS}, f, indent=1)
    f.write("\n")
print(out, len(STEPS), "steps")
