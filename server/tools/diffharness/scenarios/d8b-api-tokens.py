#!/usr/bin/env python3
"""Writes d8b-api-tokens.json: the /api-tokens routes (list, create, revoke) with valid and error inputs and the
roles, then the new tokens on /mcp (a revoked or expired token is refused).

  d8b-api-tokens.py [DIR]    # default: this folder

Base: d8b-mcp-prep.sh (sqlite or pg); pass the --var values it prints.
"""
import json
import os
import sys

WS = "/api/v1/workspaces/${ws}"
NEW_ID = "01a23dc1-0000-7000-8000-00000000dead"
STEPS = []


def step(name, method, path, tok="owner", body=None, text=None, capture=None, header=None):
    s = {"kind": "http", "name": name, "method": method, "path": path, "header": {}}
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
    STEPS.append(s)


def create(name, body, tok="owner", capture=None):
    # Capture every new token: a captured random value is compared as <val:N>.
    capture = dict(capture or {})
    capture.setdefault("tok%d" % len(STEPS), "/token")
    step(name, "POST", WS + "/api-tokens", tok=tok, body=body, capture=capture)


def mcp(name, token_var, tool="list_projects"):
    step(name, "POST", "/mcp", tok=None, header={"authorization": "Bearer ${%s}" % token_var,
                                                 "accept": "application/json, text/event-stream",
                                                 "content-type": "application/json"},
         text='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"%s","arguments":{}}}' % tool)


P = "${project}"
step("list", "GET", WS + "/api-tokens")
step("list as member", "GET", WS + "/api-tokens", tok="member")
step("list as outsider", "GET", WS + "/api-tokens", tok="outsider")
step("list signed out", "GET", WS + "/api-tokens", tok=None)
step("list bad workspace", "GET", "/api/v1/workspaces/nope/api-tokens")
step("list other workspace", "GET", "/api/v1/workspaces/${other_ws}/api-tokens")
create("create", {"name": " Agent ", "scopes": ["tasks:read", "tasks:write"], "project_ids": [P]},
       capture={"t1": "/id", "t1_token": "/token"})
create("create all projects", {"name": "All", "scopes": ["tasks:read", "docs:read"], "all_projects": True,
                               "expires_in_days": 30}, capture={"t2": "/id", "t2_token": "/token"})
create("create project_id", {"name": "One", "scopes": ["tasks:read"], "project_id": P, "project_ids": [P]})
create("create docs only drops projects", {"name": "Docs", "scopes": ["docs:read"], "project_ids": [P]})
create("create service account", {"name": "Bot", "scopes": ["tasks:read"], "service_account": True, "all_projects": True},
       capture={"t3": "/id", "t3_token": "/token"})
create("create service account docs", {"name": "Bot", "scopes": ["docs:read"], "service_account": True})
create("create export", {"name": "Export", "scopes": ["workspace:export"]})
create("create export plus", {"name": "Export", "scopes": ["workspace:export", "tasks:read"], "all_projects": True})
create("create import", {"name": "Import", "scopes": ["tasks:read", "tasks:write", "tasks:import"], "all_projects": True})
create("create mail", {"name": "Mail", "scopes": ["mail:read", "mail:write"]})
create("create chat", {"name": "Chat", "scopes": ["chat:read"]})
create("create no scopes", {"name": "x", "scopes": []})
create("create unknown scope", {"name": "x", "scopes": ["tasks:admin"]})
create("create task scope without projects", {"name": "x", "scopes": ["tasks:read"]})
create("create empty name", {"name": "  ", "scopes": ["docs:read"]})
create("create long name", {"name": "n" * 101, "scopes": ["docs:read"]})
create("create expiry 7", {"name": "Seven", "scopes": ["docs:read"], "expires_in_days": 7})
create("create expiry 10", {"name": "x", "scopes": ["docs:read"], "expires_in_days": 10})
create("create expiry negative", {"name": "x", "scopes": ["docs:read"], "expires_in_days": -1})
create("create expiry huge", {"name": "x", "scopes": ["docs:read"], "expires_in_days": 70000})
create("create bad project id", {"name": "x", "scopes": ["tasks:read"], "project_ids": ["x"]})
create("create unknown project", {"name": "x", "scopes": ["tasks:read"], "project_ids": [NEW_ID]})
create("create other workspace project", {"name": "x", "scopes": ["tasks:read"], "project_ids": ["${other_project}"]})
create("create unknown field", {"name": "x", "scopes": ["docs:read"], "bogus": 1})
create("create null scopes", {"name": "x", "scopes": None})
create("create missing name", {"scopes": ["docs:read"]})
step("create not json", "POST", WS + "/api-tokens", text="{", header={"content-type": "application/json"})
create("create as member", {"name": "Member", "scopes": ["tasks:read"], "all_projects": True}, tok="member",
       capture={"tm": "/id", "tm_token": "/token"})
create("create as admin", {"name": "Admin", "scopes": ["docs:read"]}, tok="admin")
create("create as outsider", {"name": "x", "scopes": ["docs:read"]}, tok="outsider")
create("create signed out", {"name": "x", "scopes": ["docs:read"]}, tok=None)
step("list after", "GET", WS + "/api-tokens")
step("list after as member", "GET", WS + "/api-tokens", tok="member")
mcp("mcp with the new token", "t1_token")
mcp("mcp with the service account token", "t3_token")
mcp("mcp with the member token", "tm_token")
step("revoke as member of the owner's token", "DELETE", WS + "/api-tokens/${t1}", tok="member")
step("revoke as admin", "DELETE", WS + "/api-tokens/${tm}", tok="admin")
step("revoke", "DELETE", WS + "/api-tokens/${t1}")
step("revoke again", "DELETE", WS + "/api-tokens/${t1}")
step("revoke unknown", "DELETE", WS + "/api-tokens/" + NEW_ID)
step("revoke bad id", "DELETE", WS + "/api-tokens/nope")
step("revoke signed out", "DELETE", WS + "/api-tokens/${t2}", tok=None)
step("revoke as outsider", "DELETE", WS + "/api-tokens/${t2}", tok="outsider")
mcp("mcp with the revoked token", "t1_token")
mcp("mcp with the token of a revoked member token", "tm_token")
step("mcp with the expired token", "POST", "/mcp", tok=None,
     header={"authorization": "Bearer orb_d8b_expired", "accept": "application/json, text/event-stream",
             "content-type": "application/json"},
     text='{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_projects","arguments":{}}}')
step("list at the end", "GET", WS + "/api-tokens")

if __name__ == "__main__":
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    scenario = {"version": 1, "name": "d8b-api-tokens", "origin": "http://127.0.0.1:8888", "vars": {},
                "description": "Hand-written: the /api-tokens routes with errors and roles, and the new tokens on /mcp",
                "steps": STEPS}
    path = os.path.join(directory, "d8b-api-tokens.json")
    with open(path, "w") as out:
        json.dump(scenario, out, indent=1, ensure_ascii=False)
        out.write("\n")
    print(path, len(STEPS), "steps")
