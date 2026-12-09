#!/usr/bin/env python3
"""Writes d1b-oauth.json: the OAuth 2 server that MCP clients use (oauth.rs): discovery, client registration,
authorization with PKCE, consent, approval and denial, the token exchange, refresh rotation and reuse, revocation,
the grant list and disconnect, with the extractor rejections and the OAuth errors.

Base: the dev seed (--snapshot data/orbit.sqlite, or --pg-template of a dev seed).

    python3 d1b-oauth-scenario.py DIR     # writes DIR/d1b-oauth.json
"""
import json
import os
import sys

ORIGIN = "http://127.0.0.1:8888"
BROWSER = {"origin": ORIGIN}
JSON = {"origin": ORIGIN, "content-type": "application/json"}
FORM = {"content-type": "application/x-www-form-urlencoded"}
# RFC 7636 appendix B.
VERIFIER = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
CHALLENGE = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
CALLBACK = "http://127.0.0.1:33418/callback"
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"

steps = []


def http(method, path, header=None, body=None, text=None, form=None, capture=None, name=None):
    step = {"kind": "http", "method": method, "path": path}
    if name:
        step["name"] = name
    if header is not None:
        step["header"] = dict(header)
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
    if form is not None:
        step["text"] = form
        step.setdefault("header", {}).update(FORM)
    if capture:
        step["capture"] = capture
    steps.append(step)


# Discovery and the routers' 405s.
for path in ["/.well-known/oauth-authorization-server", "/.well-known/oauth-protected-resource",
             "/.well-known/oauth-protected-resource/mcp"]:
    http("GET", path)
http("OPTIONS", "/oauth/token")
http("GET", "/oauth/token")
http("PUT", "/oauth/register")
http("OPTIONS", "/api/v1/oauth/grants")

# Registration: the Json rejections.
http("POST", "/oauth/register", name="register without content type", text='{"redirect_uris":[]}')
for text in ["", "{", "x", "[]", '"x"', "{}", '{"redirect_uris":"x"}', '{"redirect_uris":[1]}',
             '{"redirect_uris":[],"client_name":5.5}', '{"redirect_uris":[],\n"client_name":true}',
             '{"redirect_uris":["a"],"redirect_uris":[]}', '{"redirect_uris":[]} x', '{"redirect_uris":[],}',
             '{"redirect_uris":[] "a":1}', '{"redirect_uris":["\\u00e9\\ud83d\\ude00"],"client_name":-7}',
             '{"redirect_uris":[],"grant_types":[null]}', '{"redirect_uris":[],"response_types":{}}',
             '{"redirect_uris":[],"client_name":1e3}']:
    http("POST", "/oauth/register", header={"content-type": "application/json"}, text=text)
http("POST", "/oauth/register", header={"content-type": "application/json"},
     text='{"redirect_uris":["https://a.example/cb"],"pad":"' + "x" * 17000 + '"}', name="register over the limit")
# Registration: the metadata checks.
bad = [
    {"redirect_uris": []},
    {"redirect_uris": ["https://a.example/cb"] * 11},
    {"redirect_uris": ["http://a.example/cb"]},
    {"redirect_uris": ["https://a.example/cb#x"]},
    {"redirect_uris": ["https://a.example/cb#"]},
    {"redirect_uris": ["https://user@a.example/cb"]},
    {"redirect_uris": ["https://:pw@a.example/cb"]},
    {"redirect_uris": ["https://a.example/cb?code=1"]},
    {"redirect_uris": ["https://a.example/cb?x=1&state=2"]},
    {"redirect_uris": ["not a url"]},
    {"redirect_uris": ["myapp:/callback"]},
    {"redirect_uris": ["https://a.example/" + "x" * 2050]},
    {"redirect_uris": [CALLBACK], "token_endpoint_auth_method": "client_secret_basic"},
    {"redirect_uris": [CALLBACK], "grant_types": []},
    {"redirect_uris": [CALLBACK], "grant_types": ["implicit"]},
    {"redirect_uris": [CALLBACK], "response_types": ["code", "token"]},
    {"redirect_uris": [CALLBACK], "client_name": "  "},
    {"redirect_uris": [CALLBACK], "client_name": "n" * 101},
]
for body in bad:
    http("POST", "/oauth/register", body=body)
http("POST", "/oauth/register", name="register", body={
    "redirect_uris": [CALLBACK, "http://localhost/cb", "http://[::1]:9/cb", "https://Client.Example:443?x=1"],
    "client_name": "Diff client", "token_endpoint_auth_method": "none",
    "grant_types": ["authorization_code", "refresh_token"], "response_types": ["code"], "extra": {"a": [1, 2]}},
     capture={"client": "/client_id"})
http("POST", "/oauth/register", name="register with defaults", body={"redirect_uris": ["https://b.example/cb"]},
     capture={"client2": "/client_id"})

# Authorization.
AUTH = "/oauth/authorize?response_type=code&client_id=${client}&redirect_uri=" + CALLBACK.replace(":", "%3A").replace("/", "%2F") \
    + "&code_challenge=" + CHALLENGE + "&code_challenge_method=S256"
http("GET", "/oauth/authorize", name="authorize without parameters")
http("GET", "/oauth/authorize?response_type=code&response_type=code")
http("GET", "/oauth/authorize?response_type=code&client_id=x&redirect_uri=y&code_challenge=z")
http("GET", AUTH.replace("response_type=code", "response_type=token"))
http("GET", AUTH.replace("S256", "plain"))
http("GET", AUTH.replace(CHALLENGE, CHALLENGE[:-1]))
http("GET", AUTH.replace(CHALLENGE, CHALLENGE[:-1] + "!"))
http("GET", AUTH + "&state=" + "s" * 2049)
http("GET", AUTH + "&scope=tasks%3Aread+admin")
http("GET", AUTH + "&scope=")
http("GET", AUTH + "&resource=https%3A%2F%2Fother.example%2Fmcp")
http("GET", AUTH.replace("${client}", "orbit-client-unknown"))
http("GET", AUTH.replace(CALLBACK.replace(":", "%3A").replace("/", "%2F"), "http%3A%2F%2F127.0.0.1%3A1%2Fx"))
http("GET", AUTH + "&state=st+a%2Fte&scope=tasks%3Aread+tasks%3Awrite+docs%3Aread&resource=${origin}%2Fmcp",
     name="authorize", capture={"request": "header:location|after:request="})
http("GET", AUTH + "&state=deny-me", name="authorize to deny", capture={"request2": "header:location|after:request="})
http("GET", AUTH, name="authorize for a stranger", capture={"request3": "header:location|after:request="})

# Consent needs a session.
http("GET", "/api/v1/oauth/consent/${request}", name="consent without session")
http("POST", "/api/v1/oauth/consent/${request}", header=JSON, name="approve without session",
     body={"csrf_token": "x", "approved": True})
http("GET", "/api/v1/oauth/grants", name="grants without session")
http("DELETE", "/api/v1/oauth/grants/" + MISSING, header=BROWSER, name="disconnect without session")
http("POST", "/api/v1/auth/login", header=BROWSER, body={"email": "${email}", "password": "${password}"}, name="sign in")
http("GET", "/api/v1/workspaces", capture={"ws": "/0/id"})
http("GET", "/api/v1/workspaces/${ws}/projects", capture={"project": "/items/0/id"})
http("GET", "/api/v1/oauth/consent/unknown-request", name="consent of an unknown request")
http("GET", "/api/v1/oauth/consent/${request}", name="consent", capture={"csrf": "/csrf_token"})
http("GET", "/api/v1/oauth/consent/${request}", name="consent again", capture={"csrf": "/csrf_token"})

# Approval: the Json rejections, then the checks.
APPROVE = "/api/v1/oauth/consent/${request}"
http("POST", APPROVE, header=BROWSER, text="{}", name="approve without content type")
for text in ["{", "{}", '{"zzz":1}', '{"csrf_token":1}', "[]", '["a"]', '["a",true]', '"x"',
             '{"csrf_token":"a","approved":true,"workspaces":[{}]}',
             '{"csrf_token":"a","approved":true,"workspaces":[{"workspace_id":"nope"}]}',
             '{"csrf_token":"a","approved":true,"workspaces":[{"workspace_id":"' + MISSING + '","x":1}]}',
             '{"csrf_token":"a","approved":true,"workspaces":[{"workspace_id":"' + MISSING + '","project_ids":["0190f3a0-0000-4000-8000-000000000000"]}]}',
             '{"csrf_token":"a","approved":true} x', '{"csrf_token":"a","approved":null}',
             '{"csrf_token":"a","approved":true,"scopes":null}', '{"csrf_token":"a","approved":true,"workspaces":{}}']:
    http("POST", APPROVE, header=JSON, text=text)
http("POST", APPROVE, header=JSON, body={"csrf_token": "wrong", "approved": True,
                                          "workspaces": [{"workspace_id": "${ws}", "all_projects": True}]})
for body in [
    {"csrf_token": "${csrf}", "approved": True},
    {"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": MISSING, "all_projects": True}]},
    {"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": "${ws}"}]},
    {"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": "${ws}", "project_ids": [MISSING]}]},
    {"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": "${ws}", "all_projects": True},
                                                               {"workspace_id": "${ws}", "all_projects": True}]},
    {"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": "${ws}", "all_projects": True}],
     "scopes": ["tasks:read", "admin"]},
]:
    http("POST", APPROVE, header=JSON, body=body)
http("POST", APPROVE, header=JSON, name="approve", capture={"code": "/redirect_uri|after:code=|before:&"},
     body={"csrf_token": "${csrf}", "approved": True, "scopes": ["tasks:read", "tasks:write", "docs:read"],
           "workspaces": [{"workspace_id": "${ws}", "project_ids": ["${project}"]}]})
http("POST", APPROVE, header=JSON, name="approve twice",
     body={"csrf_token": "${csrf}", "approved": True, "workspaces": [{"workspace_id": "${ws}", "all_projects": True}]})
http("GET", "/api/v1/oauth/consent/${request2}", capture={"csrf2": "/csrf_token"})
http("POST", "/api/v1/oauth/consent/${request2}", header=JSON, name="deny",
     body={"csrf_token": "${csrf2}", "approved": False})
http("GET", "/api/v1/oauth/consent/${request2}", name="consent after denial")

# Token exchange.
TOKEN = "grant_type=authorization_code&client_id=${client}&code=${code}&redirect_uri=" \
    + CALLBACK.replace(":", "%3A").replace("/", "%2F") + "&code_verifier=" + VERIFIER
http("POST", "/oauth/token", text=TOKEN, name="token without content type")
http("POST", "/oauth/token", header={"content-type": "application/json"}, text=TOKEN)
http("POST", "/oauth/token", form="", name="token without fields")
http("POST", "/oauth/token", form="grant_type=x&grant_type=y&client_id=c")
http("POST", "/oauth/token", form="grant_type=password&client_id=${client}")
http("POST", "/oauth/token", form="grant_type=authorization_code&client_id=${client}")
http("POST", "/oauth/token", form="grant_type=authorization_code&client_id=${client}&code=${code}")
http("POST", "/oauth/token", form=TOKEN.replace(VERIFIER, "short"))
http("POST", "/oauth/token", form=TOKEN.replace(VERIFIER, VERIFIER[:-1] + "!"))
http("POST", "/oauth/token", form=TOKEN.replace("&redirect_uri=" + CALLBACK.replace(":", "%3A").replace("/", "%2F"), ""))
http("POST", "/oauth/token", form=TOKEN + "&resource=https%3A%2F%2Fother.example%2Fmcp")
http("POST", "/oauth/token", form=TOKEN + "&scope=admin")
http("POST", "/oauth/token", form=TOKEN.replace("${client}", "${client2}"))
http("POST", "/oauth/token", form=TOKEN.replace(VERIFIER, "A" * 43), name="token with the wrong verifier")
http("POST", "/oauth/token", form=TOKEN + "&scope=mail%3Aread", name="token with a scope not granted")
http("POST", "/oauth/token", form=TOKEN + "&scope=tasks%3Awrite&resource=${origin}%2Fmcp", name="token",
     capture={"access": "/access_token", "refresh": "/refresh_token"})
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}", name="refresh without token")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=nope")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client2}&refresh_token=${refresh}")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${refresh}", name="refresh",
     capture={"access2": "/access_token", "refresh2": "/refresh_token"})
http("GET", "/api/v1/oauth/grants", name="grants", capture={"grant": "/items/0/id"})
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${refresh}",
     name="refresh reuse revokes the connection")
http("GET", "/api/v1/oauth/grants", name="grants after reuse")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${refresh2}",
     name="refresh after revocation")
http("POST", "/oauth/token", form=TOKEN, name="code reuse")

# A second connection over all projects: disconnect and revoke.
http("GET", AUTH, capture={"request4": "header:location|after:request="})
http("GET", "/api/v1/oauth/consent/${request4}", capture={"csrf4": "/csrf_token"})
http("POST", "/api/v1/oauth/consent/${request4}", header=JSON, name="approve all projects",
     capture={"code4": "/redirect_uri|after:code=|before:&"},
     body={"csrf_token": "${csrf4}", "approved": True, "workspaces": [{"workspace_id": "${ws}", "all_projects": True}]})
http("POST", "/oauth/token", form=TOKEN.replace("${code}", "${code4}"), capture={"access4": "/access_token", "refresh4": "/refresh_token"})
http("GET", "/api/v1/oauth/grants", capture={"grant4": "/items/0/id"})
http("DELETE", "/api/v1/oauth/grants/not-an-id", header=BROWSER)
http("DELETE", "/api/v1/oauth/grants/" + MISSING, header=BROWSER)
http("DELETE", "/api/v1/oauth/grants/${grant4}", header=BROWSER, name="disconnect")
http("DELETE", "/api/v1/oauth/grants/${grant4}", header=BROWSER, name="disconnect again")
http("GET", "/api/v1/oauth/grants")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${refresh4}",
     name="refresh after disconnect")
http("POST", "/oauth/revoke", text="token=x&client_id=y", name="revoke without content type")
http("POST", "/oauth/revoke", form="token=x", name="revoke without client")
http("POST", "/oauth/revoke", form="token=${access4}&client_id=${client}", name="revoke")

# A user who is not the one that opened the consent.
http("POST", "/api/v1/auth/logout", header=BROWSER)
http("POST", "/api/v1/auth/login", header=BROWSER, body={"email": "${member_email}", "password": "${password}"},
     name="sign in as another user")
http("GET", "/api/v1/oauth/consent/${request}", name="consent taken by another user")
http("GET", "/api/v1/oauth/consent/${request3}", name="consent of a fresh request", capture={"csrf3": "/csrf_token"})
http("GET", "/api/v1/oauth/grants", name="grants of another user")

scenario = {"version": 1, "name": "d1b-oauth",
            "description": "Hand-written: the OAuth 2 server for MCP clients (oauth.rs), with every rejection and OAuth error. Base: dev seed.",
            "origin": ORIGIN,
            "vars": {"email": "test@example.com", "password": "password", "member_email": "member@example.com"},
            "steps": steps}
out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(out, "d1b-oauth.json"), "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(len(steps), "steps")
