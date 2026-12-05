#!/usr/bin/env python3
"""Writes w5-w5e-oauth.json: what d1b-oauth leaves out. OAuth tokens on /mcp (scopes, projects, revocation, expiry),
planted expired codes and tokens, a wrong verifier before the right one, client auth in the Authorization header,
refresh with scope and resource, revoke of a refresh token, loopback redirect ports, metadata variants.

    python3 w5-w5e-oauth-scenario.py [DIR]    # writes DIR/w5-w5e-oauth.json

Base: w5-w5e-prep.sh (sqlite or pg); pass the --var flags it prints.
"""
import json
import os
import sys

ORIGIN = "http://127.0.0.1:8888"
BROWSER = {"origin": ORIGIN}
JSON = {"origin": ORIGIN, "content-type": "application/json"}
FORM = {"content-type": "application/x-www-form-urlencoded"}
VERIFIER = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
CHALLENGE = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
CALLBACK = "http://127.0.0.1:33418/callback"
ENC = lambda s: s.replace(":", "%3A").replace("/", "%2F")
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"
MCP_HEAD = {"accept": "application/json, text/event-stream", "content-type": "application/json"}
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
    capture = dict(capture or {})
    # A random request id or token that nothing uses later is still captured, so that it compares as a placeholder.
    if path.startswith("/oauth/authorize") and method == "GET":
        capture.setdefault("auto_req%d" % len(steps), "header:location|after:request=")
    if path == "/oauth/token" and method == "POST":
        capture.setdefault("auto_a%d" % len(steps), "/access_token")
        capture.setdefault("auto_r%d" % len(steps), "/refresh_token")
    if capture:
        step["capture"] = capture
    steps.append(step)


def mcp(name, token, method="tools/call", tool=None, args=None, capture=None):
    params = {"name": tool, "arguments": args or {}} if tool else None
    msg = {"jsonrpc": "2.0", "id": 1, "method": method}
    if params:
        msg["params"] = params
    text = json.dumps(msg).replace('"${gone_v}"', "${gone_v}")
    http("POST", "/mcp", header=dict(MCP_HEAD, authorization="Bearer " + token), text=text, name=name, capture=capture)


def auth_url(client, challenge=CHALLENGE, redirect=CALLBACK, extra=""):
    return ("/oauth/authorize?response_type=code&client_id=%s&redirect_uri=%s&code_challenge=%s&code_challenge_method=S256"
            % (client, ENC(redirect), challenge)) + extra


def exchange_form(client, code, redirect=CALLBACK, verifier=VERIFIER, extra=""):
    return "grant_type=authorization_code&client_id=%s&code=%s&redirect_uri=%s&code_verifier=%s%s" % (
        client, code, ENC(redirect), verifier, extra)


def connect(tag, workspaces, scopes, client="${client}", extra="", verify=True):
    """authorize, consent, approve; captures code_<tag>. Needs a signed-in session."""
    http("GET", auth_url(client, extra="&resource=${origin}%2Fmcp&state=" + tag + extra), name=tag + " authorize",
         capture={"req_" + tag: "header:location|after:request="})
    http("GET", "/api/v1/oauth/consent/${req_%s}" % tag, name=tag + " consent", capture={"csrf_" + tag: "/csrf_token"})
    body = {"csrf_token": "${csrf_%s}" % tag, "approved": True, "workspaces": workspaces}
    if scopes is not None:
        body["scopes"] = scopes
    http("POST", "/api/v1/oauth/consent/${req_%s}" % tag, header=JSON, body=body, name=tag + " approve",
         capture={"code_" + tag: "/redirect_uri|after:code=|before:&"})


def token_for(tag, client="${client}"):
    http("POST", "/oauth/token", form=exchange_form(client, "${code_%s}" % tag), name=tag + " token",
         capture={"a_" + tag: "/access_token", "r_" + tag: "/refresh_token"})


ALL = [{"workspace_id": "${ws}", "all_projects": True}]
ONE = [{"workspace_id": "${ws}", "project_ids": ["${project}"]}]

# Metadata variants.
for path in ["/.well-known/oauth-authorization-server/mcp", "/.well-known/oauth-protected-resource/", "/.well-known/openid-configuration",
             "/.well-known/oauth-protected-resource/other", "/oauth/", "/oauth/authorize/", "/oauth/jwks"]:
    http("GET", path)
http("HEAD", "/.well-known/oauth-authorization-server")
http("GET", "/.well-known/oauth-authorization-server", header={"host": "evil.example", "x-forwarded-host": "evil.example"},
     name="metadata with another host")
http("POST", "/.well-known/oauth-authorization-server")

# The MCP endpoint without a good token: the 401 and its WWW-Authenticate header.
http("POST", "/mcp", header=MCP_HEAD, text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="mcp without token")
mcp("mcp with a made-up token", "orbit-mcp-a-nope", method="tools/list")
mcp("mcp with an empty bearer", "", method="tools/list")
http("POST", "/mcp", header=dict(MCP_HEAD, authorization="Basic dGVzdDp0ZXN0"), text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="mcp with basic auth")
http("GET", "/mcp", name="mcp GET without token")
http("DELETE", "/mcp", name="mcp DELETE without token")

# Planted tokens: valid, expired access, expired refresh, both expired.
mcp("planted live access", "${w5e_a_live}", method="tools/list")
mcp("planted live access list_projects", "${w5e_a_live}", tool="list_projects")
mcp("planted old access", "${w5e_a_oldaccess}", method="tools/list")
mcp("planted old refresh, access still valid", "${w5e_a_oldrefresh}", tool="list_projects")
mcp("planted dead access", "${w5e_a_dead}", method="tools/list")
mcp("refresh token as access token", "${w5e_r_live}", method="tools/list")
for k in ["oldaccess", "oldrefresh", "dead"]:
    http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${w5e_client}&refresh_token=${w5e_r_%s}" % k,
         name="planted refresh " + k, capture={"pr_" + k: "/refresh_token", "pa_" + k: "/access_token"})
mcp("access from the refreshed old access token", "${pa_oldaccess}", tool="list_projects")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${w5e_client}&refresh_token=${w5e_r_oldaccess}", name="planted refresh replayed")
mcp("access after the replay revoked the connection", "${pa_oldaccess}", method="tools/list")
mcp("planted live access after the revocation", "${w5e_a_live}", method="tools/list")
http("POST", "/oauth/token", form=exchange_form("${w5e_client}", "${w5e_expired_code}"), name="expired authorization code")
http("POST", "/oauth/token", form=exchange_form("${w5e_client}", "${w5e_expired_code}", extra="&scope=tasks%3Aread"), name="expired code with scope")

# Register clients.
http("POST", "/oauth/register", name="register", body={
    "redirect_uris": [CALLBACK, "http://127.0.0.1/cb", "http://localhost/cb", "http://[::1]/cb", "https://app.example/cb"],
    "client_name": "W5e client"}, capture={"client": "/client_id"})
http("POST", "/oauth/register", name="register second", body={"redirect_uris": ["https://b.example/cb"]}, capture={"client2": "/client_id"})

http("POST", "/api/v1/auth/login", header=BROWSER, body={"email": "${email}", "password": "${password}"}, name="sign in")
http("GET", "/api/v1/workspaces", capture={"ws": "/0/id"})
http("GET", "/api/v1/workspaces/${ws}/projects", capture={"project": "/items/0/id"})

# Authorize variants.
http("GET", auth_url("${client}").replace("&code_challenge_method=S256", ""), name="authorize without a method")
http("GET", auth_url("${client}").replace("&code_challenge_method=S256", "&code_challenge_method=s256"), name="authorize with method s256")
http("GET", auth_url("${client}").replace("&code_challenge_method=S256", "&code_challenge_method="), name="authorize with empty method")
http("GET", auth_url("${client}", redirect="http://127.0.0.1:55555/callback"), name="loopback redirect, another port")
http("GET", auth_url("${client}", redirect="http://127.0.0.1:55555/other"), name="loopback redirect, another path")
http("GET", auth_url("${client}", redirect="http://localhost:55555/cb"), name="localhost redirect, another port")
http("GET", auth_url("${client}", redirect="http://[::1]:55555/cb"), name="ipv6 loopback redirect, another port")
http("GET", auth_url("${client}", redirect="https://app.example:8443/cb"), name="https redirect, another port")
http("GET", auth_url("${client}", redirect="https://app.example/cb"), name="https redirect, registered")
http("GET", auth_url("${client}", redirect="https://APP.example/cb"), name="https redirect, other case")
http("GET", auth_url("${client}", redirect=CALLBACK + "?x=1"), name="redirect with query")
http("GET", auth_url("${client}", extra="&scope=tasks%3Aread&scope=docs%3Aread"), name="authorize with two scope params")
http("GET", auth_url("${client}", extra="&scope=tasks%3Awrite%20docs%3Aread%20chat%3Aread%20mail%3Aread%20mail%3Awrite%20docs%3Awrite"), name="authorize with all scopes")
http("GET", auth_url("${client}", extra="&state="), name="authorize with empty state")
http("GET", auth_url("${client}", extra="&resource=${origin}%2Fmcp%2F"), name="authorize resource with slash")
http("GET", auth_url("${client}", extra="&resource=${origin}%2Fmcp&resource=${origin}%2Fmcp"), name="authorize with two resources")
http("GET", auth_url("${client}", extra="&prompt=consent&nonce=n"), name="authorize with prompt")
http("GET", auth_url("${client}", challenge="A" * 128), name="authorize with a long challenge")
http("GET", auth_url("${client}", challenge="A" * 44), name="authorize with a 44 char challenge")
http("POST", "/oauth/authorize", form="response_type=code&client_id=${client}", name="authorize by POST")

# Wrong verifier first; does the code survive?
connect("v", ONE, ["tasks:read", "tasks:write"])
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_v}", verifier="B" * 43), name="wrong verifier")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_v}", redirect="http://127.0.0.1:55555/callback"), name="right verifier, other redirect")
http("POST", "/oauth/token", form=exchange_form("${client2}", "${code_v}"), name="right verifier, other client")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_v}", extra="&resource=${origin}%2Fmcp%2F"), name="with another resource")
token_for("v")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_v}", verifier="B" * 43), name="code reuse with a wrong verifier")
mcp("v list_projects", "${a_v}", tool="list_projects")
mcp("v tools/list", "${a_v}", method="tools/list")
mcp("v get_me", "${a_v}", tool="get_me")
mcp("v list_docs (no docs scope)", "${a_v}", tool="list_docs")
mcp("v list_mailboxes (no mail scope)", "${a_v}", tool="list_mailboxes")
mcp("v list_conversations (no chat scope)", "${a_v}", tool="list_conversations")
mcp("v initialize", "${a_v}", method="initialize")
mcp("v create_task", "${a_v}", tool="list_task_statuses", args={"project_id": "${project}"}, capture={"st": "/result/structuredContent/items/0/id"})
mcp("v create_task", "${a_v}", tool="create_task", args={"project_id": "${project}", "status_id": "${st}", "title": "Via OAuth"},
    capture={"oauth_task": "/result/structuredContent/id"})
mcp("v create_project (not all projects)", "${a_v}", tool="create_project", args={"name": "OAuth project", "key": "OAP"})
mcp("v get_task", "${a_v}", tool="get_task", args={"task_id": "${oauth_task}"})
mcp("v list_members", "${a_v}", tool="list_members")
for path in ["/api/public/v1/me", "/api/public/v1/workspaces/${ws}/projects", "/api/v1/workspaces/${ws}/projects", "/api/v1/auth/me", "/api/v1/oauth/grants"]:
    http("GET", path, header={"authorization": "Bearer ${a_v}"}, name="oauth token on " + path)
http("POST", "/mcp", header=dict(MCP_HEAD, authorization="Bearer ${a_v}", cookie="x=y"), text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="oauth token with a cookie")
http("POST", "/mcp", header=dict(MCP_HEAD, authorization="bearer ${a_v}"), text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="lowercase bearer scheme")
http("POST", "/mcp", header=dict(MCP_HEAD, authorization="Bearer  ${a_v}"), text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="two spaces after bearer")
http("POST", "/mcp?access_token=${a_v}", header=MCP_HEAD, text='{"jsonrpc":"2.0","id":1,"method":"tools/list"}', name="token in the query")

# Client auth in the Authorization header of the token request, and a client_secret that a public client ignores.
connect("cs", ONE, ["tasks:read"])
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_cs}", extra="&client_secret=x"), name="with client_secret")
connect("ba", ONE, ["tasks:read"])
http("POST", "/oauth/token", header={"authorization": "Basic Zm9vOmJhcg=="}, form=exchange_form("${client}", "${code_ba}"),
     name="token with basic auth and client_id")
http("POST", "/oauth/token", header={"authorization": "Basic Zm9vOmJhcg=="}, form=exchange_form("${client}", "${code_ba}"),
     name="token with basic auth, code used")
connect("b", ALL, ["tasks:read", "docs:read", "docs:write", "chat:read"])
connect("bb", ONE, ["tasks:read"])
http("POST", "/oauth/token", header={"authorization": "Bearer x"}, form=exchange_form("${client}", "${code_bb}"), name="token with bearer auth")
http("POST", "/oauth/token", form=exchange_form("", "${code_b}"), name="token with empty client")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_b}").replace("grant_type=authorization_code", "grant_type=Authorization_Code"),
     name="token with another case of grant_type")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_b}").replace("code_verifier=", "code_verifier=%20"), name="verifier with space")
http("POST", "/oauth/token", form=exchange_form("${client}", "${code_b}", extra="&scope=tasks%3Aread+docs%3Aread"), name="token with fewer scopes",
     capture={"a_b": "/access_token", "r_b": "/refresh_token"})
mcp("b tools/list", "${a_b}", method="tools/list")
mcp("b list_docs", "${a_b}", tool="list_docs")
mcp("b list_conversations", "${a_b}", tool="list_conversations")
mcp("b create_project (all projects, no tasks:write)", "${a_b}", tool="create_project", args={"name": "OAuth project", "key": "OAP"})
# Refresh: scope and resource rules.
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_b}&scope=mail%3Awrite", name="refresh asking for a scope not granted")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_b}&scope=tasks%3Aread", name="refresh with a narrower scope")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_b}&resource=${origin}%2Fmcp", name="refresh replay with resource")
mcp("b access after the refresh replay", "${a_b}", tool="list_projects")

# Revoke: a refresh token, an unknown token, the wrong client, hints.
connect("r", ALL, None)
token_for("r")
mcp("r list_projects", "${a_r}", tool="list_projects")
http("POST", "/oauth/revoke", form="token=${r_r}&client_id=${client2}", name="revoke with another client")
mcp("r still works after a revoke by another client", "${a_r}", tool="list_projects")
http("POST", "/oauth/revoke", form="token=nope&client_id=${client}", name="revoke an unknown token")
http("POST", "/oauth/revoke", form="token=${r_r}&client_id=${client}&token_type_hint=access_token", name="revoke a refresh token with a wrong hint")
mcp("r after the revoke by refresh token", "${a_r}", tool="list_projects")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_r}", name="refresh after the revoke")
http("POST", "/oauth/revoke", form="token=${r_r}&client_id=${client}", name="revoke twice")
http("POST", "/oauth/revoke", form="", name="revoke without fields")
http("POST", "/oauth/revoke", form="client_id=${client}", name="revoke without token")
http("POST", "/oauth/revoke", header={"content-type": "application/json"}, text='{"token":"x","client_id":"y"}', name="revoke as json")
http("GET", "/oauth/revoke", name="revoke by GET")

# Revoke an access token, then use its refresh token.
connect("s", ALL, None)
token_for("s")
http("POST", "/oauth/revoke", form="token=${a_s}&client_id=${client}&token_type_hint=refresh_token", name="revoke an access token")
mcp("s after the access revoke", "${a_s}", tool="list_projects")
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_s}", name="refresh after the access revoke")

# A project that goes away: the token drops out; a second project keeps it alive.
http("POST", "/api/v1/auth/logout", header=BROWSER)
mcp("create two projects", "orb_d8b_full", tool="create_project", args={"name": "Oauth gone", "key": "OGN"},
    capture={"gone": "/result/structuredContent/id", "gone_v": "/result/structuredContent/version"})
mcp("create the project that stays", "orb_d8b_full", tool="create_project", args={"name": "Oauth stays", "key": "OST"},
    capture={"stays": "/result/structuredContent/id", "stays_v": "/result/structuredContent/version"})
http("POST", "/api/v1/auth/login", header=BROWSER, body={"email": "${email}", "password": "${password}"}, name="sign in again")
connect("p", [{"workspace_id": "${ws}", "project_ids": ["${gone}", "${stays}"]}], ["tasks:read", "tasks:write"])
token_for("p")
mcp("p list_projects (two)", "${a_p}", tool="list_projects")
mcp("p delete a project", "${a_p}", tool="delete_project", args={"project_id": "${gone}", "expected_version": "${gone_v}"})
http("POST", "/oauth/token", form="grant_type=refresh_token&client_id=${client}&refresh_token=${r_p}", name="p refresh with one project left",
     capture={"a_p2": "/access_token"})
mcp("p list_projects (one)", "${a_p2}", tool="list_projects")
mcp("p create_project (not all projects)", "${a_p2}", tool="create_project", args={"name": "Nope", "key": "NOP"})
http("GET", "/api/v1/oauth/grants", name="grants after")
http("DELETE", "/api/v1/oauth/grants/not-uuid", header=BROWSER, name="disconnect a bad id")
http("GET", "/api/v1/oauth/consent/${req_p}", name="consent of a used request")
http("POST", "/api/v1/oauth/consent/${req_p}", header=JSON, body={"csrf_token": "x", "approved": False}, name="deny a used request")
http("GET", "/api/v1/oauth/consent/", name="consent without id")

scenario = {"version": 1, "name": "w5-w5e-oauth",
            "description": "Hand-written: OAuth tokens on /mcp, planted expired codes and tokens, token and revoke edge cases. Base: w5-w5e-prep.sh.",
            "origin": ORIGIN, "vars": {"email": "test@example.com", "password": "password"}, "steps": steps}
out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(out, "w5-w5e-oauth.json"), "w") as f:
    json.dump(scenario, f, indent=1)
    f.write("\n")
print(len(steps), "steps")
