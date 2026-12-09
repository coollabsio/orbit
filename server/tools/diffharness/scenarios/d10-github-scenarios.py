#!/usr/bin/env python3
"""Writes the d10-github-*.json scenarios: GitHub settings and member connections, pull request review, webhooks,
and Discord events.

Base and replay: see d10-github-prep.sh.  Usage: d10-github-scenarios.py [DIR]
"""
import hashlib
import hmac
import json
import os
import sys

ORIGIN = "http://127.0.0.1:8888"
BROWSER = {"origin": "${origin}"}
# The App registration needs a public HTTPS origin; in development it comes from the request.
HTTPS = {"origin": "https://orbit.d10g.test"}
SECRET = b"demo-webhook-secret"  # the demo app's webhook secret (github/demo.rs)
APP_ID = "999001"
INSTALLATION = 999001
REPO = "acme/orbit"
UNKNOWN = "01a23dc1-0000-7000-8000-000000d10fff"


def sha(seed):
    """demo.rs sha(): the first 20 bytes of SHA-256, as hex."""
    return hashlib.sha256(seed.encode()).hexdigest()[:40]


HEAD_482 = sha("482-head")
BASE_482 = sha("482-base")


class Scenario:
    def __init__(self, name, description):
        self.name = name
        self.description = description
        self.steps = []

    def http(self, name, method, path, token=None, body=None, text=None, header=None, capture=None):
        step = {"kind": "http", "name": name, "method": method, "path": path}
        headers = dict(header or {})
        if token:
            headers["authorization"] = "Bearer ${%s}" % (token if token.startswith("api_") else "tok_" + token)
        if token and "origin" not in headers and ("/github/manifest" in path or "/github/client" in path):
            headers["origin"] = HTTPS["origin"]
        if headers:
            step["header"] = headers
        if body is not None:
            step["json"] = body
        if text is not None:
            step["text"] = text
        if not capture and method == "POST" and path.endswith("/github/manifest"):
            # a registration's state is random: captured, it compares as a placeholder
            capture = {"mstate%d" % len(self.steps): "/action|after:state="}
        if capture:
            step["capture"] = capture
        self.steps.append(step)

    def write(self, out):
        doc = {"version": 1, "name": self.name, "description": self.description, "origin": ORIGIN,
               "steps": self.steps}
        with open(os.path.join(out, self.name + ".json"), "w") as f:
            json.dump(doc, f, indent=1, ensure_ascii=False)
            f.write("\n")


# ---- settings, the GitHub App and member connections ----

s = Scenario("d10-github-settings", "GitHub workspace and project settings, the App manifest and client, and "
             "the member connect flow (d10-github-prep.sh)")
WS = "/api/v1/workspaces/${ws}/github"
PRJ = "/api/v1/workspaces/${ws}/projects/${project}/github"
for who in ("owner", "member", "guest", "outsider", None):
    s.http(f"workspace settings by {who}", "GET", WS, who)
s.http("workspace settings of a bad id", "GET", "/api/v1/workspaces/nope/github", "owner")
s.http("workspace settings of an unknown workspace", "GET", f"/api/v1/workspaces/{UNKNOWN}/github", "owner")
s.http("workspace settings without an app", "GET", "/api/v1/workspaces/${ws2}/github", "admin2")
for who in ("owner", "member", "guest", "outsider", None):
    s.http(f"project settings by {who}", "GET", PRJ, who)
s.http("project settings of an unknown project", "GET", f"/api/v1/workspaces/${{ws}}/projects/{UNKNOWN}/github", "owner")

conn = {"installation_id": INSTALLATION, "repository": REPO, "label": "Orbit"}
s.http("save connection without session", "PUT", PRJ, body=conn, header=BROWSER)
s.http("save connection by a member", "PUT", PRJ, "member", body=conn)
s.http("save connection by a guest", "PUT", PRJ, "guest", body=conn)
s.http("save connection with an extra field", "PUT", PRJ, "owner", body={**conn, "extra": 1})
s.http("save connection without a body", "PUT", PRJ, "owner")
s.http("save connection with a text label", "PUT", PRJ, "owner", body={**conn, "label": 5})
for label in ("", "   ", "x" * 51, "a,b", "Orbit\n"):
    s.http(f"save connection with label {label!r}", "PUT", PRJ, "owner", body={**conn, "label": label})
for repo in ("acme", "acme/orbit/x", "-acme/orbit", "acme/.git", "acme/zzz", "ACME/orbit"):
    s.http(f"save connection to {repo}", "PUT", PRJ, "owner", body={**conn, "repository": repo})
s.http("save connection of an unknown installation", "PUT", PRJ, "owner", body={**conn, "installation_id": 1})
s.http("save connection with a new label", "PUT", PRJ, "owner", body={**conn, "label": "orbit-sync"})
s.http("project settings after the label", "GET", PRJ, "owner")
s.http("save the same connection again", "PUT", PRJ, "owner", body={**conn, "label": "orbit-sync"})
s.http("delete connection by a member", "DELETE", PRJ, "member")
s.http("delete connection", "DELETE", PRJ, "owner")
s.http("delete connection again", "DELETE", PRJ, "owner")
s.http("project settings without connection", "GET", PRJ, "owner")
s.http("workspace settings without connection", "GET", WS, "owner")
s.http("connect the project back", "PUT", PRJ, "owner", body=conn)

MAN = "/api/v1/workspaces/${%s}/github/manifest"
s.http("manifest without session", "POST", MAN % "ws", body={}, header=BROWSER)
s.http("manifest by a member", "POST", MAN % "ws", "member", body={})
s.http("manifest of a workspace with an app", "POST", MAN % "ws", "owner", body={})
s.http("manifest with a bad organization", "POST", MAN % "ws2", "admin2", body={"organization": "bad org"})
s.http("manifest with a long organization", "POST", MAN % "ws2", "admin2", body={"organization": "o" * 40})
s.http("manifest with an extra field", "POST", MAN % "ws2", "admin2", body={"x": 1})
s.http("manifest for an organization", "POST", MAN % "ws2", "admin2", body={"organization": "acme"})
for origin in ("http://orbit.d10g.test", "https://orbit.d10g.test/app", "https://user@orbit.d10g.test",
               "https://ORBIT.d10g.test:443", "https://orbit.d10g.test:8443", " https://orbit.d10g.test"):
    s.http(f"manifest from {origin!r}", "POST", MAN % "ws2", "admin2", body={}, header={"origin": origin})
s.http("manifest without origin", "POST", MAN % "ws2", "admin2", body={}, header={"origin": ""})
s.http("manifest for the account", "POST", MAN % "ws2", "admin2", body={"organization": None},
       capture={"manifest_state": "/action|after:state="})
s.http("manifest by an outsider", "POST", MAN % "ws2", "outsider", body={})
CB = "/api/v1/integrations/github/manifest/callback"
s.http("manifest callback without query", "GET", CB)
s.http("manifest callback without code", "GET", CB + "?state=${manifest_state}")
s.http("manifest callback with a repeated code", "GET", CB + "?code=a&code=b&state=x")
s.http("manifest callback with an unknown state", "GET", CB + "?code=abc&state=unknown-state")
s.http("manifest callback with a bad code", "GET", CB + "?code=a%20b&state=${manifest_state}")
s.http("manifest callback that GitHub refuses", "GET", CB + "?code=demo&state=${manifest_state}")
s.http("manifest callback again", "GET", CB + "?code=demo&state=${manifest_state}")
s.http("workspace settings after the manifest", "GET", "/api/v1/workspaces/${ws2}/github", "admin2")

CLI = "/api/v1/workspaces/${%s}/github/client"
client = {"client_id": "Iv1.d10g", "client_secret": "d10g-client-secret"}
s.http("client without session", "PUT", CLI % "ws", body=client, header=BROWSER)
s.http("client by a member", "PUT", CLI % "ws", "member", body=client)
s.http("client of a workspace without an app", "PUT", CLI % "ws2", "admin2", body=client)
s.http("client with an empty id", "PUT", CLI % "ws", "owner", body={**client, "client_id": " "})
s.http("client with an empty secret", "PUT", CLI % "ws", "owner", body={**client, "client_secret": ""})
s.http("client with a long id", "PUT", CLI % "ws", "owner", body={**client, "client_id": "x" * 300})
s.http("client with a missing secret", "PUT", CLI % "ws", "owner", body={"client_id": "Iv1.x"})

ME = WS + "/me"
for who in ("owner", "member", "guest", "outsider", None):
    s.http(f"connection of {who}", "GET", ME, who)
s.http("connection in a workspace without an app", "GET", "/api/v1/workspaces/${ws2}/github/me", "admin2")
s.http("connect without session", "POST", ME, body={"client": "web"}, header=BROWSER)
s.http("connect with a bad client", "POST", ME, "member2", body={"client": "desktop"})
s.http("connect web with a return URL", "POST", ME, "member2", body={"client": "web", "return_url": "https://x.test/"})
s.http("connect mobile without a return URL", "POST", ME, "member2", body={"client": "mobile"})
s.http("connect mobile to another scheme", "POST", ME, "member2",
       body={"client": "mobile", "return_url": "evil://auth/callback"})
s.http("connect without an app", "POST", "/api/v1/workspaces/${ws2}/github/me", "admin2", body={"client": "web"})
s.http("connect by an outsider", "POST", ME, "outsider", body={"client": "web"})
s.http("connect by a guest", "POST", ME, "guest", body={"client": "web"})
s.http("connect member2 (web)", "POST", ME, "member2", body={"client": "web"},
       capture={"state1": "/authorize_url|after:state=|before:&"})
UCB = "/api/v1/integrations/github/user/callback"
s.http("user callback without code", "GET", UCB + "?state=${state1}")
s.http("user callback with an unknown state", "GET", UCB + "?code=demo&state=nope")
s.http("user callback with a repeated state", "GET", UCB + "?code=demo&state=a&state=b")
s.http("user callback", "GET", UCB + "?code=demo&state=${state1}",
       capture={"finish1": "header:location|after:token=|before:&"})
s.http("user callback twice", "GET", UCB + "?code=demo&state=${state1}")
FIN = ME + "/finish"
s.http("finish without session", "POST", FIN, body={"token": "${finish1}"}, header=BROWSER)
s.http("finish with an unknown token", "POST", FIN, "member2", body={"token": "unknown-finish-token"})
s.http("finish with an extra field", "POST", FIN, "member2", body={"token": "${finish1}", "x": 1})
s.http("finish", "POST", FIN, "member2", body={"token": "${finish1}"})
s.http("finish twice", "POST", FIN, "member2", body={"token": "${finish1}"})
s.http("connection of member2 after finish", "GET", ME, "member2")
s.http("workspace settings after member2 connected", "GET", WS, "owner")
s.http("connect member2 (mobile)", "POST", ME, "member2",
       body={"client": "mobile", "return_url": "orbit://auth/callback"},
       capture={"state2": "/authorize_url|after:state=|before:&"})
s.http("user callback to the app", "GET", UCB + "?code=demo&state=${state2}",
       capture={"finish2": "header:location|after:token=|before:&"})
s.http("finish by another member", "POST", FIN, "member", body={"token": "${finish2}"})
s.http("finish after another member tried", "POST", FIN, "member2", body={"token": "${finish2}"})
s.http("connect member2 again", "POST", ME, "member2", body={"client": "web"},
       capture={"state5": "/authorize_url|after:state=|before:&"})
s.http("user callback of the second connect", "GET", UCB + "?code=demo&state=${state5}",
       capture={"finish5": "header:location|after:token=|before:&"})
s.http("finish again with a new account", "POST", FIN, "member2", body={"token": "${finish5}"})
s.http("connection of member2 with the new account", "GET", ME, "member2")
s.http("disconnect without session", "DELETE", ME, header=BROWSER)
s.http("disconnect member2", "DELETE", ME, "member2")
s.http("disconnect member2 again", "DELETE", ME, "member2")
s.http("connection of member2 after disconnect", "GET", ME, "member2")
s.http("disconnect an outsider", "DELETE", ME, "outsider")

s.http("save the client of the demo app", "PUT", CLI % "ws", "owner", body=client)
s.http("settings of an app without client", "GET", "/api/v1/workspaces/${ws3}/github", "admin2")
s.http("connect to an app without client", "POST", "/api/v1/workspaces/${ws3}/github/me", "admin2", body={"client": "web"})
s.http("save the client from another origin", "PUT", CLI % "ws3", "admin2", body=client,
       header={"origin": "https://other.d10g.test:8443"})
s.http("save the client again", "PUT", CLI % "ws3", "admin2", body=client)
s.http("settings of the app with its client", "GET", "/api/v1/workspaces/${ws3}/github", "admin2")
s.http("connect with the saved client", "POST", "/api/v1/workspaces/${ws3}/github/me", "admin2", body={"client": "web"},
       capture={"state4": "/authorize_url|after:state=|before:&"})
s.http("callback to the client's origin", "GET", UCB + "?code=demo&state=${state4}",
       capture={"finish4": "header:location|after:token=|before:&"})
s.http("workspace settings after the client", "GET", WS, "owner")
s.http("connect with the new client", "POST", ME, "member", body={"client": "web"},
       capture={"state3": "/authorize_url|after:state=|before:&"})
settings = s

# ---- pull requests ----

p = Scenario("d10-github-pulls", "GitHub pull request list, review and merge against the demo GitHub "
             "(d10-github-prep.sh)")
LIST = PRJ + "/pulls"
for who in ("owner", "member", "guest", "outsider", None):
    p.http(f"pull list by {who}", "GET", LIST, who)
for query in ("filter=open", "filter=review", "filter=mine", "filter=merged", "filter=closed", "filter=all",
              "filter=open&filter=mine", "q=webhook", "q=", "q=%20limit%20", "cursor=2", "cursor=x", "cursor=-1",
              "q=" + "x" * 300, "other=1"):
    p.http(f"pull list ?{query[:40]}", "GET", LIST + "?" + query, "owner")
p.http("pull list of an unknown project", "GET", f"/api/v1/workspaces/${{ws}}/projects/{UNKNOWN}/github/pulls",
       "owner")

PULL = WS + "/pulls/acme/orbit/%s"
P482 = PULL % "482"
for who in ("owner", "member", "guest", "outsider", None):
    p.http(f"pull 482 by {who}", "GET", P482, who)
for number in ("479", "477", "470", "466", "9999", "abc", "0", "-1", "+5", "4294967296", "99999999999999999999"):
    p.http(f"pull {number}", "GET", PULL % number, "owner")
for owner, repo in (("ACME", "Orbit"), ("acme", "zzz"), ("a..b", "orbit"), ("acme", "or bit"), ("-acme", "orbit"),
                    ("acme", ".git")):
    p.http(f"pull of {owner}/{repo}", "GET", f"{WS}/pulls/{owner}/{repo}/482", "owner")
p.http("files of 482", "GET", P482 + "/files", "owner")
p.http("files of 482 by the author", "GET", P482 + "/files", "member")
p.http("files of 9999", "GET", PULL % "9999" + "/files", "owner")
C = P482 + "/contents"
p.http("contents of the head", "GET", C + f"?path=apps/server/src/github/limit.rs&ref={HEAD_482}", "owner")
p.http("contents of the base", "GET", C + f"?path=apps/server/src/github/mod.rs&ref={BASE_482}", "owner")
p.http("contents of a renamed file", "GET", C + f"?path=docs/webhooks.md&ref={BASE_482}", "owner")
p.http("contents of an unknown file", "GET", C + f"?path=nope.rs&ref={HEAD_482}", "owner")
p.http("contents without path", "GET", C + f"?ref={HEAD_482}", "owner")
p.http("contents without ref", "GET", C + "?path=a.rs", "owner")
p.http("contents with a repeated path", "GET", C + f"?path=a&path=b&ref={HEAD_482}", "owner")
p.http("contents with a bad ref", "GET", C + "?path=a.rs&ref=abc-def", "owner")
p.http("contents with a dot path", "GET", C + f"?path=../etc/passwd&ref={HEAD_482}", "owner")
p.http("contents with an absolute path", "GET", C + f"?path=/etc/passwd&ref={HEAD_482}", "owner")
p.http("contents by an outsider", "GET", C + f"?path=a.rs&ref={HEAD_482}", "outsider")
p.http("threads of 482", "GET", P482 + "/threads", "owner")
p.http("threads of 482 by the author", "GET", P482 + "/threads", "member")
p.http("conversation of 482", "GET", P482 + "/conversation", "owner")
p.http("conversation of 9999", "GET", PULL % "9999" + "/conversation", "owner")
p.http("merge base of 482", "GET", P482 + "/merge-base", "owner")
p.http("merge base of 479", "GET", PULL % "479" + "/merge-base", "owner")

V = P482 + "/viewed"
p.http("mark viewed", "PUT", V, "owner", body={"path": "bun.lock"})
p.http("mark viewed with an empty path", "PUT", V, "owner", body={"path": ""})
p.http("mark viewed without a body", "PUT", V, "owner")
p.http("mark viewed by an outsider", "PUT", V, "outsider", body={"path": "bun.lock"})
p.http("files after viewed", "GET", P482 + "/files", "owner")
p.http("unmark viewed", "DELETE", V, "owner", body={"path": "bun.lock"})
p.http("files after unmark", "GET", P482 + "/files", "owner")

CM = P482 + "/comments"
line = {"path": "apps/server/src/github/limit.rs", "side": "RIGHT", "line": 3, "body": "Why 60?", "mode": "single",
        "head_sha": HEAD_482}
for name, change in (("a bad side", {"side": "UP"}), ("line 0", {"line": 0}), ("an empty body", {"body": "  "}),
                     ("a bad mode", {"mode": "draft"}), ("a start line only", {"start_line": 1}),
                     ("a start after the end", {"start_line": 5, "start_side": "RIGHT"}),
                     ("an empty path", {"path": ""}), ("a bad head", {"head_sha": "x-y"})):
    p.http(f"comment with {name}", "POST", CM, "owner", body={**line, **change})
p.http("comment with an extra field", "POST", CM, "owner", body={**line, "x": 1})
p.http("comment on an old head", "POST", CM, "owner", body={**line, "head_sha": sha("old")})
p.http("comment by an outsider", "POST", CM, "outsider", body=line)
p.http("comment now", "POST", CM, "owner", body=line, capture={"single_thread": "/id", "single_comment": "/comments/0/id"})
p.http("comment on a range", "POST", CM, "owner",
       body={**line, "start_line": 1, "start_side": "RIGHT", "line": 4, "mode": "pending", "head_sha": None},
       capture={"pending_thread": "/id", "pending_comment": "/comments/0/id"})
p.http("second pending comment", "POST", CM, "owner", body={**line, "line": 6, "mode": "pending"})
p.http("threads with the pending review", "GET", P482 + "/threads", "owner")

CMI = CM + "/%s"
p.http("edit a comment", "PATCH", CMI % "${single_comment}", "owner", body={"body": "Why 60 and not 100?"})
p.http("edit with an empty body", "PATCH", CMI % "${single_comment}", "owner", body={"body": " "})
p.http("edit another person's comment", "PATCH", CMI % "PRRC_demo_9001", "owner", body={"body": "mine now"})
p.http("edit a comment of another pull", "PATCH", CMI % "PRRC_demo_9999", "owner", body={"body": "x"})
p.http("edit a bad node id", "PATCH", CMI % "bad!id", "owner", body={"body": "x"})
p.http("edit by the author of the pull", "PATCH", CMI % "${single_comment}", "member", body={"body": "x"})
TH = P482 + "/threads/%s"
p.http("reply to a thread", "POST", TH % "PRRT_demo_1" + "/replies", "owner", body={"body": "Agreed."},
       capture={"reply_comment": "/id"})
p.http("reply with an empty body", "POST", TH % "PRRT_demo_1" + "/replies", "owner", body={"body": ""})
p.http("reply to an unknown thread", "POST", TH % "PRRT_demo_999" + "/replies", "owner", body={"body": "x"})
p.http("reply to a bad id", "POST", TH % "x y" + "/replies", "owner", body={"body": "x"})
p.http("resolve a thread", "PUT", TH % "PRRT_demo_1" + "/resolved", "owner")
p.http("resolve it again", "PUT", TH % "PRRT_demo_1" + "/resolved", "owner")
p.http("unresolve a thread", "DELETE", TH % "PRRT_demo_1" + "/resolved", "owner")
p.http("resolve an unknown thread", "PUT", TH % "PRRT_demo_999" + "/resolved", "owner")
p.http("delete the reply", "DELETE", CMI % "${reply_comment}", "owner")
p.http("delete another person's comment", "DELETE", CMI % "PRRC_demo_9002", "owner")
p.http("delete a bad id", "DELETE", CMI % "-", "owner")

RV = P482 + "/review"
p.http("review by the author", "POST", RV, "member", body={"event": "APPROVE", "body": ""})
p.http("review with a bad event", "POST", RV, "owner", body={"event": "LGTM", "body": ""})
p.http("empty comment review", "POST", RV, "member", body={"event": "COMMENT", "body": ""})
p.http("review by an outsider", "POST", RV, "outsider", body={"event": "APPROVE", "body": ""})
p.http("submit the pending review", "POST", RV, "owner", body={"event": "REQUEST_CHANGES", "body": "See the notes."})
p.http("conversation after the review", "GET", P482 + "/conversation", "owner")
p.http("discard without a pending review", "DELETE", RV, "owner")
p.http("pending comment for a discard", "POST", CM, "owner", body={**line, "line": 8, "mode": "pending"})
p.http("discard the pending review", "DELETE", RV, "owner")
p.http("approve", "POST", RV, "owner", body={"event": "APPROVE", "body": ""})
p.http("threads after the reviews", "GET", P482 + "/threads", "owner")

MG = P482 + "/merge"
p.http("merge with a bad method", "POST", MG, "owner", body={"method": "octopus", "expected_head_sha": HEAD_482})
p.http("merge with a bad head", "POST", MG, "owner", body={"method": "squash", "expected_head_sha": "z-z"})
p.http("merge an old head", "POST", MG, "owner", body={"method": "squash", "expected_head_sha": sha("old")})
p.http("merge a draft", "POST", PULL % "479" + "/merge", "owner",
       body={"method": "merge", "expected_head_sha": sha("479-head")})
p.http("merge by an outsider", "POST", MG, "outsider", body={"method": "squash", "expected_head_sha": HEAD_482})
p.http("merge", "POST", MG, "owner", body={"method": "squash", "commit_title": "Rate-limit deliveries",
                                           "commit_message": "", "expected_head_sha": HEAD_482})
p.http("merge again", "POST", MG, "owner", body={"method": "squash", "expected_head_sha": HEAD_482})
p.http("pull 482 after the merge", "GET", P482, "owner")
p.http("delete the branch", "DELETE", P482 + "/branch", "owner")
p.http("delete the branch by an outsider", "DELETE", P482 + "/branch", "outsider")
p.http("delete the branch of 9999", "DELETE", PULL % "9999" + "/branch", "owner")
p.http("merged list", "GET", LIST + "?filter=merged", "owner")
pulls = p

# ---- webhooks ----

w = Scenario("d10-github-webhooks", "Signed GitHub webhook deliveries: installation changes, issue and pull "
             "request sync, inbox notices (d10-github-prep.sh)")
HOOK = "/api/v1/integrations/github/webhook"


def sign(body):
    return "sha256=" + hmac.new(SECRET, body.encode(), hashlib.sha256).hexdigest()


def deliver(name, event, payload, signature=None, target=APP_ID, target_type="integration", raw=None):
    body = raw if raw is not None else json.dumps(payload, separators=(",", ":"))
    header = {"content-type": "application/json", "x-github-event": event,
              "x-github-delivery": "d10g-" + str(len(w.steps))}
    if target_type is not None:
        header["x-github-hook-installation-target-type"] = target_type
    if target is not None:
        header["x-github-hook-installation-target-id"] = target
    header["x-hub-signature-256"] = sign(body) if signature is None else signature
    w.http(name, "POST", HOOK, text=body, header=header)


repository = {"full_name": REPO, "name": "orbit", "owner": {"login": "acme"}}
installation = {"id": INSTALLATION, "account": {"login": "acme"}}
user = {"login": "mia-chen", "id": 1002}
dev = {"login": "orbit-dev", "id": 1001}


def issue(number, title, labels, state="open", body="Steps to reproduce", **extra):
    return {"number": number, "title": title, "body": body, "state": state, "user": user,
            "labels": [{"name": label} for label in labels], "html_url": f"https://github.com/{REPO}/issues/{number}",
            **extra}


def pull(number, title, labels, state="open", merged=False, **extra):
    return {"number": number, "title": title, "body": "", "state": state, "merged": merged, "draft": False,
            "user": user, "labels": [{"name": label} for label in labels], "updated_at": "2026-11-30T10:00:00Z",
            "html_url": f"https://github.com/{REPO}/pull/{number}", **extra}


ping = json.dumps({"zen": "Keep it simple.", "hook_id": 1})
w.http("ping without signature", "POST", HOOK, text=ping, header={"x-github-event": "ping"})
opened = {"action": "opened", "issue": issue(901, "Webhook retries are lost", ["Orbit", "bug"]),
          "repository": repository, "installation": installation, "sender": user}
opened_text = json.dumps(opened, separators=(",", ":"))
deliver("no signature", "issues", opened, signature="")
deliver("no app id", "issues", opened, target=None)
deliver("another target type", "issues", opened, target_type="repository")
deliver("an unknown app", "issues", opened, target="1")
deliver("an app whose secret cannot be read", "issues", opened, target="999003")
deliver("app id with a plus", "issues", opened, target="+999001")
deliver("a bad app id", "issues", opened, target="99x")
deliver("a signature of another secret", "issues", opened,
        signature="sha256=" + hmac.new(b"other", opened_text.encode(), hashlib.sha256).hexdigest())
deliver("a sha1 signature", "issues", opened, signature="sha1=" + "0" * 40)
deliver("a short signature", "issues", opened, signature=sign(opened_text)[:-2])
deliver("an upper-case signature", "issues", opened, signature=sign(opened_text).upper().replace("SHA256=", "sha256="))
good = sign(opened_text)
digits = good[len("sha256="):]
pair = next((i for i in range(0, 64, 2) if digits[i] == "0"), None)
if pair is not None:
    plus = "sha256=" + digits[:pair] + "+" + digits[pair + 1:]
    deliver("a signature with a + digit", "issues", opened, signature=plus)
deliver("invalid JSON", "issues", None, raw="{not json")
deliver("a JSON array", "issues", None, raw="[1,2]")
deliver("issue without labels", "issues", {**opened, "issue": {k: v for k, v in opened["issue"].items() if k != "labels"}})
deliver("issue without number", "issues", {**opened, "issue": {k: v for k, v in opened["issue"].items() if k != "number"}})
deliver("issue with number 0", "issues", {**opened, "issue": {**opened["issue"], "number": 0}})
deliver("issue without the issue", "issues", {k: v for k, v in opened.items() if k != "issue"})
deliver("issue of another repository", "issues", {**opened, "repository": {"full_name": "acme/zzz"}})
deliver("issue of another installation", "issues", {**opened, "installation": {"id": 5}})
deliver("issue with another label", "issues", {**opened, "issue": {**opened["issue"], "labels": [{"name": "bug"}]}})
deliver("issue opened", "issues", opened)
deliver("issue opened again", "issues", opened)
deliver("issue edited", "issues", {**opened, "action": "edited",
                                   "issue": issue(901, "Webhook retries are lost after a restart", ["Orbit"])})
deliver("issue assigned (ignored)", "issues", {**opened, "action": "assigned"})
deliver("issue unlabeled", "issues", {**opened, "action": "unlabeled", "issue": issue(901, "Unlabeled", ["bug"])})
deliver("issue edited while paused", "issues", {**opened, "action": "edited", "issue": issue(901, "Paused", ["bug"])})
deliver("issue labeled", "issues", {**opened, "action": "labeled", "issue": issue(901, "Labeled again", ["Orbit"])})
deliver("issue closed", "issues", {**opened, "action": "closed",
                                   "issue": issue(901, "Labeled again", ["Orbit"], state="closed")})
deliver("issue reopened", "issues", {**opened, "action": "reopened", "issue": issue(901, "Labeled again", ["Orbit"])})
deliver("issue that is a pull request", "issues",
        {**opened, "issue": issue(482, "A pull", ["Orbit"], pull_request={"url": "x"})})
deliver("issue with a long title", "issues", {**opened, "issue": issue(902, "T" * 600, ["Orbit"], body="b" * 70000)})
deliver("issue with an empty title", "issues", {**opened, "issue": issue(903, "  ", ["Orbit"], body=None)})

pr = {"action": "synchronize", "pull_request": pull(482, "Rate-limit GitHub webhook deliveries", ["Orbit"]),
      "repository": repository, "installation": installation, "sender": user, "number": 482}
deliver("pull synchronized", "pull_request", pr)
deliver("pull edited", "pull_request", {**pr, "action": "edited",
                                        "pull_request": pull(482, "Rate-limit webhook deliveries", ["Orbit"])})
deliver("pull opened", "pull_request", {**pr, "action": "opened", "number": 490,
                                        "pull_request": pull(490, "Faster search", ["Orbit"])})
rr = {**pr, "action": "review_requested", "requested_reviewer": dev}
deliver("review requested of orbit-dev", "pull_request", rr)
deliver("the same review request again", "pull_request", rr)
deliver("review requested later", "pull_request",
        {**rr, "pull_request": {**rr["pull_request"], "updated_at": "2026-11-30T11:00:00Z"}})
deliver("review requested of an unknown account", "pull_request", {**rr, "requested_reviewer": {"login": "x", "id": 77}})
deliver("review requested by oneself", "pull_request", {**rr, "sender": dev})
deliver("team review requested", "pull_request", {k: v for k, v in rr.items() if k != "requested_reviewer"} |
        {"requested_team": {"slug": "core"}})
review = {"action": "submitted", "review": {"id": 77001, "state": "APPROVED", "user": dev}, "pull_request":
          pull(482, "Rate-limit webhook deliveries", ["Orbit"]), "repository": repository,
          "installation": installation, "sender": dev}
deliver("review submitted", "pull_request_review", review)
deliver("review submitted again", "pull_request_review", review)
deliver("review dismissed state", "pull_request_review",
        {**review, "review": {"id": 77002, "state": "dismissed", "user": dev}})
deliver("review comment", "pull_request_review_comment",
        {"action": "created", "pull_request": {"number": 482}, "repository": repository, "installation": installation})
deliver("check run (no change)", "check_run", {"action": "completed", "check_run": {"pull_requests": [{"number": 482}]},
                                               "repository": repository, "installation": installation})
deliver("check suite completed", "check_suite",
        {"action": "completed", "check_suite": {"pull_requests": [{"number": n} for n in range(470, 495)]},
         "repository": repository, "installation": installation})
deliver("check suite of another repository", "check_suite",
        {"action": "completed", "check_suite": {"pull_requests": [{"number": 1}]},
         "repository": {"full_name": "acme/zzz"}, "installation": installation})
deliver("pull merged", "pull_request", {**pr, "action": "closed", "sender": dev,
                                        "pull_request": pull(482, "Rate-limit webhook deliveries", ["Orbit"],
                                                             state="closed", merged=True, merged_by=dev)})
deliver("pull closed without merge", "pull_request",
        {**pr, "action": "closed", "number": 490, "pull_request": pull(490, "Faster search", ["Orbit"], state="closed")})

inst = {"installation": {"id": 999002, "account": {"login": "acme-two"}}, "repository_selection": "selected",
        "sender": dev}
deliver("installation created", "installation", {**inst, "action": "created",
                                                   "repositories": [{"full_name": "acme-two/app"},
                                                                    {"full_name": "bad name"}]})
deliver("installation renamed", "installation", {**inst, "action": "new_permissions_accepted",
                                                  "installation": {"id": 999002, "account": {"login": "acme-2"}}})
deliver("repositories added", "installation_repositories",
        {**inst, "action": "added", "repositories_added": [{"full_name": "acme-two/web"}]})
deliver("repositories removed", "installation_repositories",
        {**inst, "action": "removed", "repositories_removed": [{"full_name": "acme-two/app"}]})
deliver("orbit repository removed", "installation_repositories",
        {"action": "removed", "installation": installation, "repositories_removed": [{"full_name": REPO}]})
deliver("installation suspended", "installation", {**inst, "action": "suspend"})
deliver("installation deleted", "installation", {**inst, "action": "deleted"})
deliver("installation without id", "installation", {"action": "created", "installation": {}})
s_ws = "/api/v1/workspaces/${ws}"
w.http("workspace settings after the deliveries", "GET", s_ws + "/github", "owner")
w.http("project settings after the deliveries", "GET", s_ws + "/projects/${project}/github", "owner")
w.http("owner inbox", "GET", s_ws + "/notifications", "owner")
w.http("member inbox", "GET", s_ws + "/notifications", "member")
webhooks = w

# ---- Discord ----

d = Scenario("d10-github-discord", "Discord events that create tasks (d10-github-prep.sh)")
EV = "/api/public/v1/integrations/discord/events"
event = {"event_id": "d10g-1", "message": "The export button does nothing\nSteps: open a project",
         "message_url": "https://discord.com/channels/1/2/3"}
d.http("without a token", "POST", EV, body=event)
d.http("with a bad scheme", "POST", EV, body=event, header={"authorization": "Token ${api_tw}"})
d.http("with an unknown token", "POST", EV, body=event, header={"authorization": "Bearer orb_unknown"})
d.http("with a session token", "POST", EV, "owner", body=event)
d.http("with a read token", "POST", EV, "api_tr", body=event)
d.http("with a bad body and a bad token", "POST", EV, body={"x": 1}, header={"authorization": "Bearer nope"})
d.http("with a bad body", "POST", EV, "api_tw", body={"x": 1})
d.http("without a body", "POST", EV, "api_tw")
for name, change in (("an empty event id", {"event_id": "  "}), ("a long event id", {"event_id": "e" * 201}),
                     ("an empty message", {"message": " \n "}), ("another host", {"message_url": "https://x.test/"}),
                     ("a space in the URL", {"message_url": "https://discord.com/channels/1 2"}),
                     ("a too long message", {"event_id": "d10g-long", "message": "m" * 100001}),
                     ("a long URL", {"message_url": "https://discord.com/channels/" + "1" * 2030}),
                     ("an unknown project", {"project_id": UNKNOWN}), ("a bad project", {"project_id": "x"})):
    d.http(f"with {name}", "POST", EV, "api_tw", body={**event, **change})
d.http("create a task", "POST", EV, "api_tw", body=event)
d.http("the same event again", "POST", EV, "api_tw", body=event)
d.http("the same event with another message", "POST", EV, "api_tw", body={**event, "message": "Changed"})
d.http("the longest message", "POST", EV, "api_tw", body={**event, "event_id": "d10g-max", "message": "é" * 100000})
d.http("a long first line", "POST", EV, "api_tw",
       body={**event, "event_id": "d10g-2", "message": "\n\n  " + "word " * 30 + "\nmore"})
d.http("with the all-projects token", "POST", EV, "api_tall", body={**event, "event_id": "d10g-3"})
d.http("with the all-projects token and the project", "POST", EV, "api_tall",
       body={**event, "event_id": "d10g-4", "project_id": "${project}"})
discord = d

if __name__ == "__main__":
    out = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (settings, pulls, webhooks, discord):
        scenario.write(out)
        print(scenario.name, len(scenario.steps), "steps")
