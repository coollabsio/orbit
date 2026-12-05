#!/usr/bin/env python3
"""Writes the w5-w5a-*.json scenarios into DIR (default: this folder).

w5-w5a-pubhooks.json   public API webhooks (webhooks:manage tokens): auth, roles, CRUD, deliveries, retry, rotate.
                       Deliveries go to the d8b-webhooks-receiver, which must listen on 127.0.0.1:25001.
w5-w5a-account.json    PUT/DELETE /auth/avatar, GET /users/{id}/avatar, POST /auth/two-factor/totp/setup.
w5-w5a-teamspaces.json POST/PATCH/DELETE/move of /workspaces/{id}/teamspaces, with every role.

Base: w5-w5a-prep.sh sqlite|pg (prints the --var flags).
"""
import base64
import json
import os
import re
import sys

RECEIVER = "http://127.0.0.1:25001"
BASE = "/api/public/v1/workspaces/${ws}"
WS = "/api/v1/workspaces/${ws}"
NEW_ID = "01a23dc1-0000-7000-8000-00000005a0ff"
PNG = base64.b64encode(base64.b64decode(
    "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
)).decode()
PNG2 = base64.b64encode(b"\x89PNG\r\n\x1a\n" + b"second picture").decode()
JPEG = base64.b64encode(b"\xff\xd8\xff\xe0\x00\x10JFIF\x00fake jpeg").decode()
WEBP = base64.b64encode(b"RIFF\x10\x00\x00\x00WEBPVP8 fake").decode()


def step(method, path, tok="owner", base=WS, body=None, capture=None, header=None, text=None, name=None,
         multipart=None, kind="http"):
    s = {"kind": kind, "method": method, "path": base + path, "header": {}}
    if tok:
        s["header"]["authorization"] = "Bearer ${%s}" % (tok if tok.startswith("api_") else "tok_" + tok)
    if header:
        s["header"].update(header)
    if body is not None:
        encoded = json.dumps(body, ensure_ascii=False)
        numeric = re.sub(r'"(\$\{\w+_v\})"', r"\1", encoded)
        if numeric == encoded:
            s["json"] = body
        else:
            text = numeric
            s["header"].setdefault("content-type", "application/json")
    if text is not None:
        s["text"] = text
    if multipart is not None:
        s["multipart"] = multipart
    if capture:
        s["capture"] = capture
    if name:
        s["name"] = name
    return s


def pub(method, path, tok="api_owner", **kw):
    return step(method, path, tok=tok, base=BASE, **kw)


def wait(conn):
    return [
        {"kind": "ws_open", "conn": conn, "path": WS + "/events", "header": {"authorization": "Bearer ${tok_owner}"}},
        {"kind": "ws_recv", "conn": conn},
        {"kind": "ws_recv", "conn": conn},
        {"kind": "ws_close", "conn": conn},
    ]


def project(key, var):
    return [
        step("POST", "/projects", body={"name": "W5 " + key, "key": key, "color": "#123456"}, capture={var: "/id"}),
        step("GET", "/projects/${%s}/statuses" % var, capture={var + "_s": "/items/0/id"}),
    ]


def valid(**change):
    body = {"name": "Valid", "url": RECEIVER + "/ok/valid", "event_types": ["task.created"], "project_ids": ["${pa}"]}
    for k, v in change.items():
        if v is ...:
            body.pop(k)
        else:
            body[k] = v
    return body


def hook(name, url, events, projects, var, tok="api_owner", **extra):
    body = {"name": name, "url": url, "event_types": events, "project_ids": projects}
    body.update(extra)
    return pub("POST", "/webhooks", tok=tok, body=body, capture={var: "/id", var + "_secret": "/signing_secret"})


def pubhooks():
    s = project("W5A", "pa") + project("W5B", "pb")
    j = {"content-type": "application/json"}
    # Authentication and who may call.
    s += [
        pub("GET", "/webhooks", tok=None, name="no token"),
        pub("POST", "/webhooks", tok=None, text="{", header=j, name="no token before the body"),
        pub("GET", "/webhooks", tok="api_x", header={"authorization": "Bearer orb_nope"}, name="unknown token"),
        pub("GET", "/webhooks", tok=None, header={"authorization": "Basic abc"}, name="basic scheme"),
        pub("GET", "/webhooks", tok="owner", name="session token is not an API token"),
        pub("GET", "/webhooks", tok="api_noscope", name="token without webhooks:manage"),
        pub("GET", "/webhooks", tok="api_member", name="creator is a member"),
        pub("POST", "/webhooks", tok="api_member", text="{", header=j, name="member, bad body"),
        pub("GET", "/webhooks", tok="api_bot", name="service account token"),
        pub("GET", "/webhooks", tok="api_outsider", name="token of another workspace"),
        step("GET", "/api/public/v1/workspaces/${other_ws}/webhooks", base="", tok="api_owner", name="other workspace in path"),
        step("GET", "/api/public/v1/workspaces/${other_ws}/webhooks", base="", tok="api_outsider", name="outsider in its own"),
        step("GET", "/api/public/v1/workspaces/nope/webhooks", base="", tok="api_owner", name="bad workspace id"),
        pub("GET", "/webhooks", tok="api_admin", name="admin, none yet"),
        pub("GET", "/webhooks", name="owner, none yet"),
        pub("PUT", "/webhooks", body={}, name="method not allowed"),
    ]
    # Bodies.
    s += [
        pub("POST", "/webhooks", text="{}", header={"content-type": "text/plain"}, name="not JSON"),
        pub("POST", "/webhooks", text="[]", header=j, name="an array"),
        pub("POST", "/webhooks", body=valid(project_ids=...), name="missing project_ids"),
        pub("POST", "/webhooks", body=valid(extra=1), name="unknown field"),
        pub("POST", "/webhooks", body=valid(event_types=["task.purged"]), name="unknown event"),
        pub("POST", "/webhooks", body=valid(enabled="yes"), name="text enabled"),
    ]
    for field, value, name in [
        ("name", "  ", "blank name"), ("name", "n" * 101, "name of 101"),
        ("url", "not a url", "url not a URL"), ("url", "ftp://hooks.example.com/x", "ftp url"),
        ("event_types", [], "no event types"), ("project_ids", [], "no projects"),
        ("project_ids", ["nope"], "bad project id"), ("project_ids", [NEW_ID], "unknown project"),
        ("project_ids", ["${other_project}"], "project of another workspace"),
    ]:
        s.append(pub("POST", "/webhooks", body=valid(**{field: value}), name=name))
    # Valid ones. w1 fails (500), w2 is delivered, w3 is off, w4 is made by the admin.
    s += [
        hook(" Alpha hook ", RECEIVER + "/fail/w1", ["task.updated", "task.created", "task.created"], ["${pa}", "${pa}"], "w1"),
        hook("Beta hook", RECEIVER + "/ok/w2", ["task.created", "task.updated"], ["${pb}"], "w2"),
        hook("Off hook", RECEIVER + "/ok/w3", ["task.created"], ["${pb}", "${pa}"], "w3", enabled=False),
        hook("Admin hook", RECEIVER + "/ok/w4", ["task.deleted"], ["${pa}"], "w4", tok="api_admin"),
        pub("GET", "/webhooks", name="list"),
        pub("GET", "/webhooks", tok="api_admin", name="admin list"),
        pub("GET", "/webhooks/${w1}"),
        pub("GET", "/webhooks/nope"),
        pub("GET", "/webhooks/" + NEW_ID),
        pub("GET", "/webhooks/${w1}", tok="api_member"),
        pub("GET", "/webhooks/${w1}", tok="api_noscope"),
        pub("GET", "/webhooks/${w1}", tok="api_outsider"),
        pub("PATCH", "/webhooks/${w4}", body={}, name="empty patch"),
        pub("PATCH", "/webhooks/${w4}", body={"name": " Renamed ", "url": RECEIVER + "/ok/w4b", "enabled": True}),
        pub("PATCH", "/webhooks/${w4}", body={"event_types": ["task.deleted", "task.updated"], "project_ids": ["${pb}", "${pa}"]}),
        pub("PATCH", "/webhooks/${w4}", body={"url": "gopher://x"}),
        pub("PATCH", "/webhooks/${w4}", body={"event_types": []}),
        pub("PATCH", "/webhooks/${w4}", body={"color": "red"}),
        pub("PATCH", "/webhooks/${w4}", text="{", header=j, name="bad json"),
        pub("PATCH", "/webhooks/nope", body={"name": "x"}),
        pub("PATCH", "/webhooks/" + NEW_ID, body={}),
        pub("PATCH", "/webhooks/${w4}", tok="api_member", body={"name": "x"}),
        pub("PATCH", "/webhooks/${w4}", tok="api_noscope", body={"name": "x"}),
        pub("GET", "/webhooks/${w4}"),
    ]
    # Events through the web API (session), seen by the receiver.
    s += [
        step("POST", "/tasks", body={"project_id": "${pa}", "status_id": "${pa_s}", "title": "W5 one"}, capture={"t1": "/id"}),
        step("POST", "/tasks", body={"project_id": "${pb}", "status_id": "${pb_s}", "title": "W5 two"}, capture={"t2": "/id"}),
        step("PATCH", "/tasks/${t1}", body={"expected_version": 0, "priority": "high"}),
    ]
    s += wait("wait1")
    s += [
        pub("GET", "/webhooks/${w1}/deliveries", capture={"d1": "/0/id"}),
        pub("GET", "/webhooks/${w2}/deliveries", capture={"d2": "/0/id"}),
        pub("GET", "/webhooks/${w3}/deliveries", name="disabled: none"),
        pub("GET", "/webhooks/${w1}/deliveries", tok="api_member"),
        pub("GET", "/webhooks/${w1}/deliveries", tok="api_noscope"),
        pub("GET", "/webhooks/${w1}/deliveries", tok=None),
        pub("GET", "/webhooks/nope/deliveries"),
        pub("GET", "/webhooks/" + NEW_ID + "/deliveries"),
        pub("POST", "/webhooks/${w1}/deliveries/${d1}/retry", name="pending: not retryable"),
        pub("POST", "/webhooks/${w2}/deliveries/${d2}/retry", name="succeeded: not retryable"),
        pub("POST", "/webhooks/${w1}/deliveries/nope/retry"),
        pub("POST", "/webhooks/${w1}/deliveries/" + NEW_ID + "/retry"),
        pub("POST", "/webhooks/${w2}/deliveries/${d1}/retry", name="delivery of another webhook"),
        pub("POST", "/webhooks/${w1}/deliveries/${d1}/retry", tok="api_member"),
        pub("POST", "/webhooks/${w1}/deliveries/${d1}/retry", tok="api_noscope"),
        pub("POST", "/webhooks/${w1}/deliveries/${d1}/retry", tok=None),
        pub("PATCH", "/webhooks/${w1}", body={"enabled": False}, name="turning it off cancels"),
        pub("GET", "/webhooks/${w1}/deliveries"),
        pub("POST", "/webhooks/${w1}/deliveries/${d1}/retry", name="cancelled: retried"),
        pub("GET", "/webhooks/${w1}/deliveries", name="after the retry"),
    ]
    # Secrets and deletes. Only w3, with no deliveries, gets a new secret (the receiver checks signatures with
    # the secret in the database).
    s += [
        pub("POST", "/webhooks/${w3}/rotate-secret", capture={"w3_secret2": "/signing_secret"}),
        pub("POST", "/webhooks/nope/rotate-secret"),
        pub("POST", "/webhooks/" + NEW_ID + "/rotate-secret"),
        pub("POST", "/webhooks/${w1}/rotate-secret", tok="api_member"),
        pub("POST", "/webhooks/${w1}/rotate-secret", tok="api_noscope"),
        pub("POST", "/webhooks/${w1}/rotate-secret", tok=None),
        pub("POST", "/webhooks/${w1}/rotate-secret", tok="api_outsider"),
        pub("DELETE", "/webhooks/${w2}", tok="api_member"),
        pub("DELETE", "/webhooks/${w2}", tok="api_noscope"),
        pub("DELETE", "/webhooks/${w2}", tok="api_admin"),
        pub("DELETE", "/webhooks/${w2}"),
        pub("GET", "/webhooks/${w2}/deliveries"),
        pub("DELETE", "/webhooks/nope"),
        pub("GET", "/webhooks", name="final list"),
    ]
    s += wait("wait2")
    s += [pub("GET", "/webhooks/${w1}/deliveries")]
    return s


def part(name, data, filename="a.png", ctype="image/png"):
    return {"name": name, "filename": filename, "content_type": ctype, "binary": data}


def account():
    s = []
    mp = lambda *parts: list(parts)
    # Avatar upload.
    s += [
        step("PUT", "/api/v1/auth/avatar", base="", tok=None, multipart=mp(part("file", PNG)), name="no session"),
        step("PUT", "/api/v1/auth/avatar", base="", tok=None, header={"authorization": "Bearer nope"}, multipart=mp(part("file", PNG)), name="unknown session"),
        step("GET", "/api/v1/auth/me", base="", name="me before"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", PNG))),
        step("GET", "/api/v1/auth/me", base="", name="me after"),
        step("PUT", "/api/v1/auth/avatar", base="", tok="admin", multipart=mp(part("file", JPEG, "a.jpg", "image/jpeg"))),
        step("PUT", "/api/v1/auth/avatar", base="", tok="member", multipart=mp(part("file", WEBP, "a.webp", "image/webp"))),
        step("PUT", "/api/v1/auth/avatar", base="", tok="outsider", multipart=mp(part("file", PNG2))),
        step("PUT", "/api/v1/auth/avatar", base="", tok="admin", multipart=mp(part("file", PNG2)), name="replace"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", PNG, "x.txt", "text/plain")), name="png named txt"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", base64.b64encode(b"<svg onload=alert(1)/>").decode(), "a.svg", "image/svg+xml")), name="svg"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", base64.b64encode(b"GIF89a....").decode(), "a.gif", "image/gif")), name="gif"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", base64.b64encode(b"RIFF\x00\x00\x00\x00WAVEfmt ").decode(), "a.wav", "audio/wav")), name="riff wave"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", base64.b64encode(b"\x89PNG").decode())), name="short png magic"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", ""))), 
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("other", PNG)), name="wrong field name"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=[], name="no parts"),
        step("PUT", "/api/v1/auth/avatar", base="", text="{}", header={"content-type": "application/json"}, name="json body"),
        step("PUT", "/api/v1/auth/avatar", base="", text="plain", header={"content-type": "text/plain"}, name="text body"),
        step("PUT", "/api/v1/auth/avatar", base="", text="--x\r\nbroken", header={"content-type": "multipart/form-data; boundary=x"}, name="broken multipart"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("other", PNG), part("file", PNG2)), name="file after another field"),
        step("PUT", "/api/v1/auth/avatar", base="", multipart=mp(part("file", PNG), part("file", PNG2)), name="two file fields"),
    ]
    chunk = "RIFFabcdWEBP" + "x" * 1012  # the harness repeats text, not binary: a WebP header is plain text
    for kib, label in [(512, "exactly 512 KiB"), (513, "513 KiB"), (600, "600 KiB"), (3072, "3 MiB")]:
        big = {"name": "file", "filename": "big.webp", "content_type": "image/webp", "text": chunk, "repeat": kib}
        s.append(step("PUT", "/api/v1/auth/avatar", base="", tok="member", multipart=[big], name=label))
        s.append(step("GET", "/api/v1/auth/me", base="", tok="member", name="me after " + label))
    # Reading. owner shares the workspace with admin and member; outsider shares none.
    s += [
        step("GET", "/api/v1/auth/me", base="", capture={"owner_id": "/id"}),
        step("GET", "/api/v1/auth/me", base="", tok="admin", capture={"admin_id": "/id"}),
        step("GET", "/api/v1/auth/me", base="", tok="outsider", capture={"out_id": "/id"}),
        step("GET", "/api/v1/auth/me", base="", tok="member", capture={"member_id": "/id"}),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", name="own"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", tok="admin", name="admin reads owner"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", tok="outsider", name="outsider reads owner: no shared workspace"),
        step("GET", "/api/v1/users/${out_id}/avatar", base="", tok="outsider", name="outsider reads own"),
        step("GET", "/api/v1/users/${out_id}/avatar", base="", name="owner reads outsider"),
        step("GET", "/api/v1/users/${admin_id}/avatar", base="", tok="member", name="jpeg replaced by png"),
        step("GET", "/api/v1/users/${member_id}/avatar", base="", tok="owner", name="member avatar after big uploads"),
        step("GET", "/api/v1/users/${owner_id}/avatar?v=1", base="", name="with v"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", tok=None, name="no session"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", tok=None, header={"authorization": "Bearer nope"}, name="unknown session"),
        step("GET", "/api/v1/users/nope/avatar", base="", name="bad id"),
        step("GET", "/api/v1/users/" + NEW_ID + "/avatar", base="", name="unknown user"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", header={"if-none-match": "\"x\""}, name="if-none-match"),
        step("GET", "/api/v1/users/${owner_id}/avatar", base="", header={"range": "bytes=0-3"}, name="range"),
        step("HEAD", "/api/v1/users/${owner_id}/avatar", base="", name="head"),
        step("POST", "/api/v1/users/${owner_id}/avatar", base="", name="post not allowed"),
    ]
    # Remove.
    s += [
        step("DELETE", "/api/v1/auth/avatar", base="", tok=None, name="no session"),
        step("DELETE", "/api/v1/auth/avatar", base="", tok="admin"),
        step("DELETE", "/api/v1/auth/avatar", base="", tok="admin", name="again"),
        step("GET", "/api/v1/users/${admin_id}/avatar", base="", name="after delete"),
        step("GET", "/api/v1/auth/me", base="", tok="admin", name="me after delete"),
        step("DELETE", "/api/v1/auth/avatar", base="", tok="outsider"),
        step("PUT", "/api/v1/auth/avatar", base="", tok="admin", multipart=mp(part("file", JPEG, "a.jpg", "image/jpeg")), name="upload again"),
        step("GET", "/api/v1/users/${admin_id}/avatar", base="", name="admin avatar again"),
    ]
    # TOTP setup.
    t = "/api/v1/auth/two-factor/totp/setup"
    s += [
        step("POST", t, base="", tok=None, body={"password": "password"}, name="no session"),
        step("POST", t, base="", tok=None, text="{", header={"content-type": "application/json"}, name="no session before the body"),
        step("POST", t, base="", body={}, name="no password"),
        step("POST", t, base="", body={"password": None}, name="null password"),
        step("POST", t, base="", body={"password": "wrong"}, name="wrong password"),
        step("POST", t, base="", body={"password": ""}, name="empty password"),
        step("POST", t, base="", body={"password": "password", "extra": 1}, name="unknown field"),
        step("POST", t, base="", body={"password": 5}, name="number password"),
        step("POST", t, base="", text="{", header={"content-type": "application/json"}, name="bad json"),
        step("POST", t, base="", text="x", header={"content-type": "text/plain"}, name="text body"),
        step("POST", t, base="", name="empty body"),
        step("POST", t, base="", tok="admin", body={"password": "password"}, name="user without a usable password"),
        step("POST", t, base="", tok="admin", body={}, name="user without a usable password, no password"),
        step("POST", t, base="", body={"password": "password"}, capture={"secret": "/secret"}),
        step("POST", t, base="", body={"password": "password"}, name="second setup replaces the first"),
        step("GET", t, base="", name="get not allowed"),
    ]
    return s


def teamspaces():
    s = [
        step("GET", "/teamspaces", capture={"general": "/items/0/id", "general_v": "/items/0/version"}),
    ]
    T = "/teamspaces"
    s += project("TSA", "pa") + project("TSB", "pb")
    s += [
        # Who may call.
        step("GET", T, tok=None, name="no session"),
        step("POST", T, tok=None, body={"name": "x"}, name="no session create"),
        step("POST", T, tok=None, header={"authorization": "Bearer nope"}, body={"name": "x"}, name="unknown session"),
        step("POST", "/api/v1/workspaces/nope/teamspaces", base="", body={"name": "x"}, name="bad workspace id"),
        step("POST", "/api/v1/workspaces/${other_ws}/teamspaces", base="", body={"name": "x"}, name="not a member"),
        step("POST", "/api/v1/workspaces/" + NEW_ID + "/teamspaces", base="", body={"name": "x"}, name="unknown workspace"),
        step("GET", T, tok="outsider", name="outsider list"),
        step("GET", T, tok="member", name="member list"),
        step("GET", T, tok="admin", name="admin list"),
        # Create.
        step("POST", T, body={"name": "  Alpha  ", "icon": "📚"}, capture={"a": "/id", "a_v": "/version"}),
        step("POST", T, tok="admin", body={"name": "Admin made"}, capture={"b": "/id", "b_v": "/version"}),
        step("POST", T, tok="member", body={"name": "Member made"}, capture={"c": "/id", "c_v": "/version"}),
        step("POST", T, tok="outsider", body={"name": "Outsider made"}),
        step("POST", T, body={"name": "Alpha"}, name="duplicate name"),
        step("POST", T, body={"name": "   "}),
        step("POST", T, body={"name": ""}),
        step("POST", T, body={"name": "x" * 101}),
        step("POST", T, body={"name": "é" * 100}, capture={"d": "/id", "d_v": "/version"}),
        step("POST", T, body={"name": "Ok", "icon": " "}),
        step("POST", T, body={"name": "Ok", "icon": "x" * 65}),
        step("POST", T, body={"name": "Ok", "icon": None}, capture={"e": "/id", "e_v": "/version"}),
        step("POST", T, body={"icon": "x"}),
        step("POST", T, body={"name": 5}),
        step("POST", T, body={"name": "Ok", "extra": 1}),
        step("POST", T, text="{", header={"content-type": "application/json"}),
        step("POST", T, text="{}", header={"content-type": "text/plain"}),
        step("GET", T, name="list after creates"),
        # Update.
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "name": " Alpha renamed ", "icon": "🔥"}, capture={"a_v": "/version"}),
        step("PATCH", T + "/${a}", body={"expected_version": 0, "name": "Stale"}, name="stale version"),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "icon": None}, capture={"a_v": "/version"}, name="clear icon"),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}"}, capture={"a_v": "/version"}, name="no changes"),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "name": "Alpha renamed"}, capture={"a_v": "/version"}, name="same name"),
        step("PATCH", T + "/${a}", body={"name": "No version"}),
        step("PATCH", T + "/${a}", body={"expected_version": -1, "name": "x"}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "name": "  "}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "name": "x" * 101}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "icon": " "}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "extra": 1}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "name": None}, name="null name"),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "project_id": "${pa}"}, capture={"a_v": "/version"}, name="attach project"),
        step("PATCH", T + "/${b}", body={"expected_version": "${b_v}", "project_id": "${pa}"}, name="project taken"),
        step("PATCH", T + "/${b}", body={"expected_version": "${b_v}", "project_id": "${other_project}"}, name="project of another workspace"),
        step("PATCH", T + "/${b}", body={"expected_version": "${b_v}", "project_id": NEW_ID}, name="unknown project"),
        step("PATCH", T + "/${b}", body={"expected_version": "${b_v}", "project_id": "nope"}, name="bad project id"),
        step("PATCH", T + "/${b}", body={"expected_version": "${b_v}", "project_id": "${pb}"}, capture={"b_v": "/version"}),
        step("PATCH", T + "/${a}", body={"expected_version": "${a_v}", "project_id": None}, capture={"a_v": "/version"}, name="detach project"),
        step("PATCH", T + "/${c}", tok="member", body={"expected_version": "${c_v}", "name": "Member renamed"}, capture={"c_v": "/version"}),
        step("PATCH", T + "/${a}", tok="member", body={"expected_version": "${a_v}", "name": "By member"}, capture={"a_v": "/version"}, name="member edits other's"),
        step("PATCH", T + "/${a}", tok="outsider", body={"expected_version": "${a_v}", "name": "x"}),
        step("PATCH", "/api/v1/workspaces/${other_ws}/teamspaces/${a}", base="", tok="outsider", body={"expected_version": 0, "name": "x"}, name="other workspace"),
        step("PATCH", T + "/nope", body={"expected_version": 0, "name": "x"}),
        step("PATCH", T + "/" + NEW_ID, body={"expected_version": 0, "name": "x"}),
        step("PATCH", T + "/${a}", tok=None, body={"expected_version": 0}),
        step("GET", T, name="list after updates"),
        # Move.
        step("POST", T + "/${d}/move", body={"expected_version": "${d_v}", "position": 0}, capture={"d_v": "/items/0/version"}),
        step("GET", T, capture={"d_v": "/items/0/version"}),
        step("POST", T + "/${e}/move", body={"expected_version": "${e_v}", "position": 99}),
        step("POST", T + "/${e}/move", body={"expected_version": 0, "position": 1}, name="stale"),
        step("POST", T + "/${e}/move", body={"expected_version": "${e_v}", "position": -1}),
        step("POST", T + "/${e}/move", body={"expected_version": "${e_v}"}, name="no position"),
        step("POST", T + "/${e}/move", body={"position": 1}, name="no version"),
        step("POST", T + "/${e}/move", body={"expected_version": "${e_v}", "position": 1.5}),
        step("POST", T + "/${e}/move", body={"expected_version": "${e_v}", "position": 1, "extra": 1}),
        step("POST", T + "/${e}/move", tok="member", body={"expected_version": "${e_v}", "position": 1}, name="member moves"),
        step("POST", T + "/${e}/move", tok="outsider", body={"expected_version": "${e_v}", "position": 1}),
        step("POST", T + "/nope/move", body={"expected_version": 0, "position": 1}),
        step("POST", T + "/" + NEW_ID + "/move", body={"expected_version": 0, "position": 1}),
        step("POST", T + "/${general}/move", body={"expected_version": "${general_v}", "position": 0}, name="general to the front"),
        step("POST", T + "/${e}/move", tok=None, body={"expected_version": 0, "position": 1}),
        step("GET", T, capture={"e_v": "/items/1/version"}, name="list after moves"),
        # Delete: a teamspace with a page is refused.
        step("POST", "/pages", body={"title": "In Alpha", "teamspace_id": "${a}"}, capture={"page": "/id"}),
        step("DELETE", T + "/${a}?expected_version=${a_v}", name="not empty"),
        step("DELETE", T + "/${a}?expected_version=${a_v}", tok="member", name="member deletes"),
        step("DELETE", T + "/${d}", name="no version"),
        step("DELETE", T + "/${d}?expected_version=abc"),
        step("DELETE", T + "/${d}?expected_version=0", name="stale"),
        step("DELETE", T + "/${d}?expected_version=${d_v}&x=1", name="extra query"),
        step("DELETE", T + "/${b}?expected_version=${b_v}", tok="admin", name="admin deletes, project teamspace"),
        step("DELETE", T + "/${b}?expected_version=${b_v}", tok="admin", name="again"),
        step("DELETE", T + "/${c}?expected_version=${c_v}", tok="outsider"),
        step("DELETE", "/api/v1/workspaces/${other_ws}/teamspaces/${e}?expected_version=${e_v}", base="", tok="outsider", name="other workspace"),
        step("DELETE", T + "/nope?expected_version=0"),
        step("DELETE", T + "/" + NEW_ID + "?expected_version=0"),
        step("DELETE", T + "/${e}?expected_version=${e_v}", tok=None),
        step("GET", T, name="list after deletes"),
    ]
    return s


def write(directory, name, description, steps):
    scenario = {"version": 1, "name": name, "description": description, "origin": "http://127.0.0.1:8888",
                "vars": {}, "steps": steps}
    with open(os.path.join(directory, name + ".json"), "w") as out:
        json.dump(scenario, out, indent=1, ensure_ascii=False)
        out.write("\n")


if __name__ == "__main__":
    d = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    write(d, "w5-w5a-pubhooks", "Hand-written: public API webhooks", pubhooks())
    write(d, "w5-w5a-account", "Hand-written: avatar and TOTP setup", account())
    write(d, "w5-w5a-teamspaces", "Hand-written: teamspace routes with every role", teamspaces())
