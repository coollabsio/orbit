#!/usr/bin/env python3
"""Writes the hand-written D6 chat extras scenarios: files, custom emoji and stickers, reports and blocks, incoming
webhooks, interactivity, events reads, link previews and the image proxy.

Base: d6-extras-prep.sh (sqlite or pg); its vars are d6-prep.sh's. The base has two planted webhooks in the default
channel with known secrets: Reader (events on) and Poster (events off).

    python3 d6-extras-scenarios.py DIR   # writes DIR/d6-chat-extras-{files,images,safety,hooks}.json
"""
import importlib.util
import os
import sys

_spec = importlib.util.spec_from_file_location(
    "d6", os.path.join(os.path.dirname(os.path.abspath(__file__)), "d6-scenarios.py"))
d6 = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(d6)

Scenario, OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, NOBODY = (d6.Scenario, d6.OWNER, d6.MEMBER, d6.ADMIN, d6.GUEST,
                                                           d6.OUTSIDER, d6.NOBODY)
ADMIN_ID, GUEST_ID, OUTSIDER_ID, MISSING, UPPER, V4 = (d6.ADMIN_ID, d6.GUEST_ID, d6.OUTSIDER_ID, d6.MISSING, d6.UPPER,
                                                       d6.V4)
CHAT, ORIGIN = d6.CHAT, d6.ORIGIN
HOOKS = "/api/v1/hooks/chat/"
READER_ID = "01a23dc1-0000-7000-8000-00000000d6e1"
POSTER_ID = "01a23dc1-0000-7000-8000-00000000d6e2"
READER_SECRET = "d6c2-reader-secret-00000000000000000000000000"
POSTER_SECRET = "d6c2-poster-secret-00000000000000000000000000"
# A PNG and a WebP signature with a few bytes after (the routes check the signature, not the pixels).
PNG = "iVBORw0KGgpkNmMyLWZha2UtcG5nLTE="
PNG2 = "iVBORw0KGgpkNmMyLWZha2UtcG5nLTI="
WEBP = "UklGRhAAAABXRUJQVlA4IGQ2YzI="
GIF = "R0lGODlhZDZjMg=="
# A port where nothing listens: clicks and previews fail the same way on both sides.
DEAD = "http://127.0.0.1:9"


def part(name="file", filename="a.txt", text=None, binary=None, ctype="text/plain", repeat=0):
    p = {"name": name}
    if filename is not None:
        p["filename"] = filename
    if ctype:
        p["content_type"] = ctype
    if text is not None:
        p["text"] = text
    if binary is not None:
        p["binary"] = binary
    if repeat:
        p["repeat"] = repeat
    return p


def multipart(s, method, path, parts, header=OWNER, capture=None, name=None):
    step = {"kind": "http", "method": method, "path": path, "header": dict(header), "multipart": parts}
    if capture:
        step["capture"] = capture
    if name:
        step["name"] = name
    s.steps.append(step)


def raw(s, method, path, header, text, content_type=None, capture=None):
    step = {"kind": "http", "method": method, "path": path, "header": dict(header), "text": text}
    if content_type is not None:
        step["header"]["content-type"] = content_type
    if capture:
        step["capture"] = capture
    s.steps.append(step)


def random_value(s, status, field, value):
    """Marks the last step's field as random: a want with another value of the same shape lets replay learn each
    side's value and compare it as a placeholder (a hand-written scenario has no recording to learn from)."""
    s.steps[-1]["want"] = {"status": status, "json": {field: value}}


def hook_url(n):
    # A space keeps the whole text from reading as one token, so replay learns the id and the secret apart.
    return "x x/01a23dc1-0000-7000-8000-00000000fff%d/D6C2RECORDEDSECRET%d%s" % (n, n, "A" * 24)


def channel(s, name, var, members=("${member_id}", ADMIN_ID), kind="private"):
    s.http("POST", CHAT + "/conversations", body={"name": name, "kind": kind, "member_ids": list(members)},
           capture={var: "/result/id"})


def files():
    s = Scenario("d6-chat-extras-files",
                 "Hand-written: chat file uploads, downloads, files of a conversation, sends and forwards with "
                 "files. Base: d6-extras-prep.sh.")
    up = CHAT + "/files"
    # Errors before the body: session, workspace, size query.
    multipart(s, "POST", up, [part(text="x")], header=NOBODY)
    multipart(s, "POST", up, [part(text="x")], header=OUTSIDER)
    for workspace in ("nope", MISSING, UPPER):
        multipart(s, "POST", "/api/v1/workspaces/" + workspace + "/chat/files", [part(text="x")])
    for query in ("?width=x", "?width=-1", "?width=4294967296", "?width=1&width=2", "?height=", "?height=1.5",
                  "?width=%31%32&other=1"):
        multipart(s, "POST", up + query, [part(text="x")])
    # Bad bodies.
    raw(s, "POST", up, OWNER, "{}", "application/json")
    raw(s, "POST", up, OWNER, "x", "multipart/form-data")
    raw(s, "POST", up, OWNER, "--diffh-boundary--\r\n", "multipart/form-data; boundary=diffh-boundary")
    raw(s, "POST", up, OWNER,
        "--diffh-boundary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"a.txt\"\r\n\r\nabc",
        "multipart/form-data; boundary=diffh-boundary")
    multipart(s, "POST", up, [part(name="other", text="a")])
    multipart(s, "POST", up, [part(text="a"), part(text="b")])
    multipart(s, "POST", up, [part(name="note", filename=None, text="x", ctype="")])
    multipart(s, "POST", up, [part(filename="   ", text="a")])
    multipart(s, "POST", up, [part(filename="", text="a")])
    # Uploads.
    multipart(s, "POST", up, [part(filename="notes.txt", text="hello chat files")], capture={"f1": "/id"})
    multipart(s, "POST", up + "?width=640&height=480",
              [part(filename="pic.png", binary=PNG, ctype="image/png")], capture={"f2": "/id"})
    multipart(s, "POST", up + "?width=0", [part(filename="dir/sub\\name.gif", binary=GIF, ctype="image/gif")],
              capture={"f3": "/id"})
    multipart(s, "POST", up, [part(filename="mine.txt", text="member file")], header=MEMBER,
              capture={"mf": "/id"})
    multipart(s, "POST", up, [part(filename="guest.txt", text="guest file")], header=GUEST,
              capture={"gf": "/id"})
    multipart(s, "POST", up, [part(filename="empty.txt", text="")])
    # Download: the uploader only, until a message takes it.
    for header in (OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, NOBODY):
        s.http("GET", up + "/${f1}", header=header)
    for file_id in ("${f2}", "${f3}", "${mf}", "nope", MISSING, UPPER):
        s.http("GET", up + "/" + file_id)
    s.http("GET", up + "/${mf}", header=MEMBER)
    # Send with files.
    channel(s, "d6c2-files", "fc")
    channel(s, "d6c2-files-2", "fc2", members=("${member_id}",))
    for ids in ([MISSING], ["nope"], ["${mf}"], ["${f1}", "${f1}"], [None], "x", ["${f1}"] * 11):
        s.send("fc", "with files", file_ids=ids)
    s.send("fc", "", file_ids=["${f1}", "${f2}"], capture={"fm": "/result/id"})
    s.send("fc", "taken again", file_ids=["${f1}"])
    s.send("fc", "member file", header=MEMBER, file_ids=["${mf}", "${f3}"])
    s.send("fc", "member own file", header=MEMBER, file_ids=["${mf}"], capture={"mm": "/result/id"})
    for header in (OWNER, MEMBER, ADMIN, GUEST, OUTSIDER):
        s.http("GET", up + "/${f1}", header=header)
    s.http("GET", up + "/${f2}", header=MEMBER)
    s.http("GET", up + "/${mf}", header=ADMIN)
    # Files of a conversation.
    for header in (OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, NOBODY):
        s.http("GET", CHAT + "/conversations/${fc}/files", header=header)
    for conversation in ("nope", MISSING):
        s.http("GET", CHAT + "/conversations/" + conversation + "/files")
    # Forward with files: a copy that keeps them, and outlives the original.
    s.http("POST", CHAT + "/messages/${fm}/forward", body={"conversation_id": "${fc2}", "nonce": "d6c2-fw1"},
           capture={"fw": "/result/id"})
    s.http("POST", CHAT + "/messages/${fm}/forward", header=ADMIN,
           body={"conversation_id": "${fc2}", "nonce": "d6c2-fw2"})
    s.http("GET", CHAT + "/conversations/${fc2}/files", header=MEMBER)
    s.http("DELETE", CHAT + "/messages/${fm}")
    s.http("GET", CHAT + "/conversations/${fc}/files")
    s.http("GET", CHAT + "/conversations/${fc2}/files", header=MEMBER)
    s.http("GET", up + "/${f1}", header=MEMBER)
    s.http("GET", CHAT + "/conversations/${fc2}/messages", header=MEMBER)
    s.http("DELETE", CHAT + "/messages/${mm}", header=MEMBER)
    s.http("GET", up + "/${mf}", header=MEMBER)
    return s


def images():
    s = Scenario("d6-chat-extras-images",
                 "Hand-written: custom emoji and stickers, with every error and role, and sticker messages. "
                 "Base: d6-extras-prep.sh.")
    for kind, limit_kib in (("emoji", 256), ("stickers", 512)):
        base = CHAT + "/" + kind
        for header in (OWNER, MEMBER, GUEST, OUTSIDER, NOBODY):
            s.http("GET", base, header=header)
        for workspace in ("nope", MISSING):
            s.http("GET", "/api/v1/workspaces/" + workspace + "/chat/" + kind)
        png = [part(filename="i.png", binary=PNG, ctype="image/png")]
        # Create: errors.
        multipart(s, "POST", base + "?name=d6nobody", png, header=NOBODY)
        multipart(s, "POST", base + "?name=d6member", png, header=MEMBER)
        multipart(s, "POST", base + "?name=d6guest", png, header=GUEST)
        multipart(s, "POST", base + "?name=d6outsider", png, header=OUTSIDER)
        for query in ("", "?name=", "?name=Bad%20Name", "?name=" + "x" * 65, "?name=a&name=b", "?other=1",
                      "?name=%F0%9F%98%80", "?name=bad:colon", "?name=" + "y" * 32):
            multipart(s, "POST", base + query, png)
        raw(s, "POST", base + "?name=d6json", OWNER, "{}", "application/json")
        raw(s, "POST", base + "?name=d6nob", OWNER, "x", "multipart/form-data")
        raw(s, "POST", base + "?name=d6none", OWNER, "--diffh-boundary--\r\n",
            "multipart/form-data; boundary=diffh-boundary")
        multipart(s, "POST", base + "?name=d6field", [part(name="image", filename="i.png", binary=PNG,
                                                           ctype="image/png")])
        multipart(s, "POST", base + "?name=d6text", [part(text="not an image")])
        multipart(s, "POST", base + "?name=d6empty", [part(filename="e.png", text="", ctype="image/png")])
        multipart(s, "POST", base + "?name=d6big", [part(filename="b.png", text="x" * 1024, ctype="image/png",
                                                         repeat=limit_kib + 1)])
        # Create: a PNG by the owner, a WebP by an admin; the last `file` field wins.
        multipart(s, "POST", base + "?name=d6blink", png, capture={kind + "1": "/id"})
        multipart(s, "POST", base + "?name=D6Blink", png)
        multipart(s, "POST", base + "?name=d6blink", png, header=ADMIN)
        multipart(s, "POST", base + "?name=d6wave", [part(filename="w.webp", binary=WEBP, ctype="image/webp")],
                  header=ADMIN, capture={kind + "2": "/id"})
        multipart(s, "POST", base + "?name=d6twice", [part(filename="1.png", binary=PNG, ctype="image/png"),
                                                      part(filename="2.gif", binary=GIF, ctype="image/gif")],
                  capture={kind + "3": "/id"})
        for header in (OWNER, MEMBER, GUEST):
            s.http("GET", base, header=header)
        # Image.
        for header in (OWNER, MEMBER, GUEST, OUTSIDER, NOBODY):
            s.http("GET", base + "/${%s1}/image" % kind, header=header)
        s.http("GET", base + "/${%s2}/image" % kind)
        s.http("GET", base + "/${%s3}/image" % kind)
        for image_id in ("nope", MISSING, UPPER):
            s.http("GET", base + "/" + image_id + "/image")
        # Delete.
        for header in (MEMBER, GUEST, OUTSIDER, NOBODY):
            s.http("DELETE", base + "/${%s2}" % kind, header=header)
        for image_id in ("nope", MISSING):
            s.http("DELETE", base + "/" + image_id)
        s.http("DELETE", base + "/${%s2}" % kind)
        s.http("DELETE", base + "/${%s2}" % kind, header=ADMIN)
        s.http("GET", base + "/${%s2}/image" % kind)
        s.http("GET", base, header=MEMBER)
    # Reactions with a custom emoji.
    channel(s, "d6c2-stickers", "sc")
    s.send("sc", "react here", capture={"rm": "/result/id"})
    for emoji in ("d6blink", "d6wave", "d6nothing", "d6twice"):
        s.http("PUT", CHAT + "/messages/${rm}/reactions/" + emoji, header=MEMBER)
    # Sticker messages: with or without text, and they outlive their sticker.
    s.send("sc", "", sticker_id="${stickers1}", capture={"st1": "/result/id"})
    s.send("sc", "with text", header=MEMBER, sticker_id="${stickers3}")
    for sticker in (MISSING, "nope", "${stickers2}", "${emoji1}"):
        s.send("sc", "", sticker_id=sticker)
    s.send("sc", "", header=MEMBER, sticker_id="${stickers1}", thread_root_id="${rm}")
    s.http("DELETE", CHAT + "/stickers/${stickers1}")
    s.http("GET", CHAT + "/conversations/${sc}/messages", header=MEMBER)
    s.http("PATCH", CHAT + "/messages/${st1}", body={"body": "edited sticker"})
    s.http("DELETE", CHAT + "/emoji/${emoji1}")
    s.http("GET", CHAT + "/conversations/${sc}/messages", header=MEMBER)
    return s


def safety():
    s = Scenario("d6-chat-extras-safety",
                 "Hand-written: reports of chat messages and blocked people. Base: d6-extras-prep.sh.")
    channel(s, "d6c2-safety", "rc")
    s.send("rc", "member says something", header=MEMBER, capture={"m1": "/result/id"})
    s.send("rc", "owner says something", capture={"m2": "/result/id"})
    s.send("rc", "admin says something", header=ADMIN, capture={"m3": "/result/id"})
    report = CHAT + "/messages/${m1}/report"
    s.bad_bodies("POST", report)
    for body in ({}, {"reason": "nope"}, {"reason": "spam", "note": "x" * 501}, {"reason": None},
                 {"reason": "spam", "note": None}, {"reason": "Spam"}, {"reason": "spam", "extra": 1}):
        s.http("POST", report, body=body)
    for header in (OUTSIDER, GUEST, NOBODY):
        s.http("POST", report, header=header, body={"reason": "spam"})
    s.http("POST", CHAT + "/messages/${m2}/report", body={"reason": "spam"})
    for message in ("nope", MISSING):
        s.http("POST", CHAT + "/messages/" + message + "/report", body={"reason": "spam"})
    s.http("POST", report, body={"reason": "harassment", "note": "  rude  "}, capture={"r1": "/id"})
    s.http("POST", report, body={"reason": "spam", "note": "again"})
    s.http("POST", report, header=ADMIN, body={"reason": "other"})
    s.http("POST", CHAT + "/messages/${m2}/report", header=MEMBER, body={"reason": "inappropriate"},
           capture={"r2": "/id"})
    s.http("POST", CHAT + "/messages/${m3}/report", header=MEMBER, body={"reason": "spam", "note": "x" * 500},
           capture={"r3": "/id"})
    for header in (OWNER, ADMIN, MEMBER, GUEST, OUTSIDER, NOBODY):
        s.http("GET", CHAT + "/reports", header=header)
    # Delete the reported message.
    for header in (MEMBER, GUEST, OUTSIDER, NOBODY):
        s.http("DELETE", CHAT + "/reports/${r1}/message", header=header)
    for report_id in ("nope", MISSING):
        s.http("DELETE", CHAT + "/reports/" + report_id + "/message")
    s.http("DELETE", CHAT + "/reports/${r1}/message", header=ADMIN)
    s.http("DELETE", CHAT + "/reports/${r1}/message")
    s.http("DELETE", CHAT + "/messages/${m3}", header=ADMIN)
    s.http("DELETE", CHAT + "/reports/${r3}/message")
    s.http("GET", CHAT + "/reports")
    s.http("GET", CHAT + "/conversations/${rc}/messages", header=MEMBER)
    # Blocks.
    blocks = "/api/v1/chat/blocks"
    for header in (OWNER, MEMBER, OUTSIDER, NOBODY):
        s.http("GET", blocks, header=header)
    for target in ("nope", MISSING, UPPER, OUTSIDER_ID, "${member_id}"):
        s.http("PUT", blocks + "/" + target, header=ADMIN)
    s.http("PUT", blocks + "/" + ADMIN_ID, header=ADMIN)
    s.http("PUT", blocks + "/" + ADMIN_ID, header=NOBODY)
    s.http("PUT", blocks + "/" + ADMIN_ID, header=MEMBER)
    s.http("PUT", blocks + "/" + GUEST_ID, header=MEMBER)
    s.http("GET", blocks, header=MEMBER)
    s.http("GET", blocks, header=ADMIN)
    # The blocked admin cannot open or write a DM with the member; the member still can open one.
    s.http("POST", CHAT + "/dms", header=ADMIN, body={"user_ids": ["${member_id}"]})
    s.http("POST", CHAT + "/dms", header=ADMIN, body={"user_ids": ["${member_id}", GUEST_ID]})
    s.http("POST", CHAT + "/dms", header=MEMBER, body={"user_ids": [ADMIN_ID]}, capture={"dm": "/result/id"})
    s.send("dm", "from the blocker", header=MEMBER)
    s.send("dm", "to the blocker", header=ADMIN)
    s.send("rc", "admin in a channel", header=ADMIN)
    s.http("GET", CHAT + "/conversations/${rc}/messages", header=MEMBER)
    s.http("DELETE", blocks + "/" + ADMIN_ID, header=MEMBER)
    s.http("DELETE", blocks + "/" + ADMIN_ID, header=MEMBER)
    for target in ("nope", MISSING, OUTSIDER_ID):
        s.http("DELETE", blocks + "/" + target, header=MEMBER)
    s.http("DELETE", blocks + "/" + ADMIN_ID, header=NOBODY)
    s.send("dm", "to the unblocked", header=ADMIN)
    s.http("GET", blocks, header=MEMBER)
    return s


def WS(rest):
    return d6.WS + rest


def hooks():
    s = Scenario("d6-chat-extras-hooks",
                 "Hand-written: incoming webhooks (good and bad secrets, JSON and form bodies, Slack payloads), "
                 "action responses, interactivity settings, clicks, events reads, link previews and the image "
                 "proxy. Base: d6-extras-prep.sh.")
    channel(s, "d6c2-hooks", "hc")
    channel(s, "d6c2-hooks-2", "hc2", members=("${member_id}",))
    webhooks = CHAT + "/conversations/${hc}/webhooks"
    for header in (OWNER, MEMBER, ADMIN, GUEST, OUTSIDER, NOBODY):
        s.http("GET", webhooks, header=header)
    for conversation in ("nope", MISSING):
        s.http("GET", CHAT + "/conversations/" + conversation + "/webhooks")
    s.http("GET", CHAT + "/conversations/${general}/webhooks")
    # Create: errors.
    s.bad_bodies("POST", webhooks)
    for body in ({}, {"name": ""}, {"name": "   "}, {"name": "x" * 81}, {"name": "ok", "icon_url": "http://a.b/i.png"},
                 {"name": "ok", "icon_url": "https://a.b/" + "i" * 2048}, {"name": "ok", "icon_url": "not a url"},
                 {"name": 5}, {"name": "ok", "icon_url": None, "extra": 1}):
        s.http("POST", webhooks, body=body)
    for header in (GUEST, OUTSIDER, NOBODY):
        s.http("POST", webhooks, header=header, body={"name": "nope"})
    # Create, list, update, rotate.
    s.http("POST", webhooks, body={"name": "  Deploy bot  ", "icon_url": "https://example.com/i.png"},
           capture={"wh": "/webhook/id", "whpath": "/url|after:/hooks/chat/"})
    random_value(s, 201, "url", hook_url(1))
    s.http("POST", webhooks, header=MEMBER, body={"name": "Member bot"})
    s.http("POST", webhooks, body={"name": "Second bot"},
           capture={"wh2": "/webhook/id", "wh2path": "/url|after:/hooks/chat/"})
    random_value(s, 201, "url", hook_url(2))
    s.http("GET", webhooks)
    s.http("GET", webhooks, header=MEMBER)
    hook = webhooks + "/${wh}"
    s.bad_bodies("PATCH", hook)
    s.http("PATCH", hook, body={"name": ""})
    s.http("PATCH", hook, header=MEMBER, body={"name": "Taken"})
    s.http("PATCH", webhooks + "/" + MISSING, body={"name": "x"})
    s.http("PATCH", CHAT + "/conversations/${hc2}/webhooks/${wh}", body={"name": "x"})
    s.http("PATCH", hook, body={"name": "Deploys", "icon_url": None})
    s.http("PATCH", webhooks + "/${wh2}", header=MEMBER, body={"name": "Member bot 2"})
    # Incoming posts.
    post = HOOKS + "${whpath}"
    s.http("POST", post, header={}, body={"text": "Build *passed* <https://ci.example.com|details>"})
    raw(s, "POST", post, {}, "payload=%7B%22text%22%3A%22from+a+form%22%7D", "application/x-www-form-urlencoded")
    raw(s, "POST", post, {}, "other=1&payload=%7B%22text%22%3A%22second%22%7D&payload=x",
        "application/x-www-form-urlencoded")
    raw(s, "POST", post, {}, "other=1", "application/x-www-form-urlencoded")
    raw(s, "POST", post, {}, '{"text":"x"}', "text/plain")
    raw(s, "POST", post, {}, '{"text":"x"}')
    raw(s, "POST", post, {}, '{"text":"x"}', "Application/JSON; charset=utf-8")
    for text in ("{", "[]", '["only text"]', "null", "5", '{"text": 5}', '{"text":"a"} x', '{"mrkdwn":"no"}'):
        raw(s, "POST", post, {}, text, "application/json")
    for body in ({}, {"text": "   "}, {"text": "*bold* _it_ ~st~ <!here> <@" + MISSING + ">", "mrkdwn": False},
                 {"text": "x", "blocks": "nope"}, {"text": "x", "blocks": [{"type": "unknown"}]},
                 {"text": "fallback", "blocks": [{"type": "section", "text": {"type": "mrkdwn", "text": "*Hi*"}}]},
                 {"text": "x", "blocks": [{"type": "section"}]},
                 {"text": "above", "attachments": [{"color": "good", "title": "T", "text": "body",
                                                    "fields": [{"title": "a", "value": "b", "short": True}]}]},
                 {"attachments": [{"color": "#zzz", "fallback": "fb"}]},
                 {"text": "x", "attachments": "nope"},
                 {"text": "x", "thread_ts": "1700000000.000100"},
                 {"text": "x", "thread_ts": MISSING},
                 {"text": "x", "thread_ts": "  "},
                 {"text": "named", "username": "  " + "N" * 90 + "  ", "icon_url": "https://example.com/a.png",
                  "icon_emoji": ":ghost:"},
                 {"text": "icons", "icon_url": "http://example.com/a.png", "icon_emoji": "ghost"},
                 {"text": "extra fields", "channel": "#other", "unfurl_links": True, "blocks": None},
                 {"text": "t" * 41000}):
        s.http("POST", post, header={}, body=body)
    s.http("GET", CHAT + "/conversations/${hc}/messages?limit=1", capture={"root": "/items/0/id"})
    s.http("POST", post, header={}, body={"text": "in the thread", "thread_ts": "${root}"})
    s.http("POST", HOOKS + "${wh2path}", header={}, body={"text": "from the member's hook"})
    # Bad ids and secrets: all 404.
    for path in ("${wh}/wrong-secret", "nope/secret", MISSING + "/secret", UPPER + "/secret", READER_ID + "/x",
                 READER_ID + "/" + READER_SECRET):
        s.http("POST", HOOKS + path, header={}, body={"text": "x"})
    raw(s, "POST", HOOKS + "${wh}/wrong-secret", {}, "x", "text/plain")
    s.http("GET", HOOKS + "${whpath}", header={})
    # Rotate: the old URL stops working.
    for header in (GUEST, OUTSIDER, NOBODY):
        s.http("POST", hook + "/rotate", header=header)
    s.http("POST", webhooks + "/" + MISSING + "/rotate")
    s.http("POST", hook + "/rotate", capture={"whpath2": "/url|after:/hooks/chat/"})
    random_value(s, 200, "url", hook_url(3))
    s.http("POST", post, header={}, body={"text": "old url"})
    s.http("POST", HOOKS + "${whpath2}", header={}, body={"text": "new url"})
    # Reads with the secret of a webhook with events on (the planted Reader in #general).
    read = HOOKS + READER_ID + "/messages"
    s.send("general", "a member root for the reader", header=MEMBER, capture={"groot": "/result/id"})
    s.send("general", "a reply", header=ADMIN, thread_root_id="${groot}")
    for header in ({}, {"authorization": "Bearer " + READER_SECRET}, {"authorization": "Bearer  " + READER_SECRET + " "},
                   {"authorization": "bearer " + READER_SECRET}, {"authorization": "Bearer wrong"},
                   {"authorization": READER_SECRET}):
        s.http("GET", read + "?limit=2", header=header)
    s.http("GET", HOOKS + POSTER_ID + "/messages", header={"authorization": "Bearer " + POSTER_SECRET})
    s.http("GET", HOOKS + "nope/messages", header={"authorization": "Bearer " + READER_SECRET})
    reader = {"authorization": "Bearer " + READER_SECRET}
    for query in ("?thread_ts=${groot}", "?thread_ts=nope", "?thread_ts=" + MISSING, "?before=nope",
                  "?before=${groot}&limit=1", "?limit=abc", "?limit=0", "?limit=101", "?limit=-1",
                  "?limit=1&limit=2", "?thread_ts=a&thread_ts=b", "?other=1&limit=3"):
        s.http("GET", read + query, header=reader)
    s.http("GET", read + "?limit=1", header=reader, capture={"next": "/next_before"})
    s.http("GET", read + "?limit=1&before=${next}", header=reader)
    s.http("POST", HOOKS + READER_ID + "/" + READER_SECRET, header={},
           body={"text": "reader answers", "thread_ts": "${groot}"})
    s.http("GET", read + "?thread_ts=${groot}", header=reader)
    # Interactivity settings.
    inter = hook + "/interactivity"
    s.bad_bodies("PUT", inter)
    for body in ({}, {"request_url": "ftp://example.com/x"}, {"request_url": "not a url"},
                 {"request_url": "https://example.com/" + "x" * 2048}, {"request_url": None, "events": True},
                 {"request_url": "https://user:pw@example.com/x"}, {"request_url": "https://example.com/x",
                                                                    "events": "yes"}):
        s.http("PUT", inter, body=body)
    for header in (MEMBER, GUEST, OUTSIDER, NOBODY):
        s.http("PUT", inter, header=header, body={"request_url": DEAD + "/x"})
    s.http("GET", hook + "/signing-secret")
    random_value(s, 200, "signing_secret", "D6C2RECORDEDSIGNING0" + "A" * 24)
    s.http("PUT", inter, body={"request_url": DEAD + "/clicks", "events": True})
    s.http("PUT", webhooks + "/${wh2}/interactivity", header=MEMBER, body={"request_url": DEAD + "/m"})
    s.http("GET", hook + "/signing-secret", capture={"sign1": "/signing_secret"})
    random_value(s, 200, "signing_secret", "D6C2RECORDEDSIGNING1" + "A" * 24)
    s.http("GET", hook + "/signing-secret", header=MEMBER)
    s.http("POST", hook + "/signing-secret/rotate", header=MEMBER)
    s.http("POST", hook + "/signing-secret/rotate", capture={"sign2": "/signing_secret"})
    random_value(s, 200, "signing_secret", "D6C2RECORDEDSIGNING2" + "A" * 24)
    s.http("GET", hook + "/signing-secret")
    s.http("GET", webhooks)
    # A message with a button, and clicks on it.
    s.http("POST", HOOKS + "${whpath2}", header={}, body={
        "text": "Deploy?",
        "blocks": [{"type": "actions", "block_id": "b1", "elements": [
            {"type": "button", "text": {"type": "plain_text", "text": "Go"}, "action_id": "go", "value": "v1",
             "style": "primary"},
            {"type": "button", "text": {"type": "plain_text", "text": "Docs"}, "url": "https://example.com/d"}]}]})
    s.http("GET", CHAT + "/conversations/${hc}/messages?limit=1", capture={"bm": "/items/0/id"})
    click = CHAT + "/messages/${bm}/actions"
    s.bad_bodies("POST", click)
    for body in ({"block_id": "b1"}, {"block_id": "b1", "action_id": "nope"}, {"block_id": "b2", "action_id": "go"},
                 {"block_id": "b1", "action_id": "go", "extra": 1}):
        s.http("POST", click, body=body)
    for header in (GUEST, OUTSIDER, NOBODY):
        s.http("POST", click, header=header, body={"block_id": "b1", "action_id": "go"})
    s.http("POST", CHAT + "/messages/${root}/actions", body={"block_id": "b1", "action_id": "go"})
    s.http("POST", CHAT + "/messages/" + MISSING + "/actions", body={"block_id": "b1", "action_id": "go"})
    s.http("POST", click, header=MEMBER, body={"block_id": "b1", "action_id": "go"})
    for header in (OWNER, MEMBER, GUEST, OUTSIDER):
        s.http("GET", hook + "/deliveries", header=header)
    # Action responses: unknown tokens.
    for path in ("${wh}/responses/nope", "nope/responses/x", MISSING + "/responses/x"):
        s.http("POST", HOOKS + path, header={}, body={"text": "x"})
    raw(s, "POST", HOOKS + "${wh}/responses/nope", {}, "x", "text/plain")
    # Turning the request URL off turns events off.
    s.http("PUT", inter, body={"request_url": None, "events": True})
    s.http("GET", hook + "/signing-secret")
    s.http("POST", click, body={"block_id": "b1", "action_id": "go"})
    s.http("GET", hook + "/deliveries")
    # Delete.
    for header in (GUEST, OUTSIDER, NOBODY):
        s.http("DELETE", hook, header=header)
    s.http("DELETE", webhooks + "/" + MISSING)
    s.http("DELETE", hook)
    s.http("DELETE", hook)
    s.http("POST", HOOKS + "${whpath2}", header={}, body={"text": "deleted"})
    s.http("GET", webhooks)
    s.http("GET", CHAT + "/conversations/${hc}/messages")
    # An archived channel refuses posts, and its webhooks stay listed.
    s.http("POST", CHAT + "/conversations/${hc}/archive")
    s.http("POST", HOOKS + "${wh2path}", header={}, body={"text": "archived"})
    s.http("GET", webhooks)
    s.http("PATCH", webhooks + "/${wh2}", header=MEMBER, body={"name": "After archive"})
    # Link previews and the image proxy: local addresses only, so nothing leaves the machine.
    preview = CHAT + "/link-preview"
    for query in ("", "?url=", "?url=nope", "?url=" + DEAD + "/page", "?url=http://localhost:9/x",
                  "?url=ftp://example.com/x", "?url=x&url=y", "?url=" + DEAD + "&extra=1"):
        s.http("GET", preview + query)
    for header in (MEMBER, GUEST, OUTSIDER, NOBODY):
        s.http("GET", preview + "?url=" + DEAD + "/page", header=header)
    image = "/api/v1/image"
    for query in ("", "?u=", "?u=nope", "?u=" + DEAD + "/i.png", "?u=http://10.0.0.1/i.png",
                  "?u=data:image/png;base64,AAAA", "?u=a&u=b", "?u=" + DEAD + "/i.png&x=1"):
        s.http("GET", image + query)
    for header in (MEMBER, OUTSIDER, NOBODY):
        s.http("GET", image + "?u=" + DEAD + "/i.png", header=header)
    return s


def main():
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in (files(), images(), safety(), hooks()):
        steps = scenario.steps
        # Every scenario starts by learning the default channel.
        steps.insert(0, {"kind": "http", "method": "GET", "path": CHAT + "/conversations", "header": dict(OWNER),
                         "capture": {"general": "/0/id"}})
        scenario.write(directory)


if __name__ == "__main__":
    main()
