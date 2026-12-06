#!/usr/bin/env python3
"""Writes d7a-reading.json: D7a S2, reading mail. Thread lists (folders, mailbox, label, starred, unread, sent,
pages), a thread, changes to one or many threads, counts, search (each operator), me, the view document with its
parts, raw, attachment downloads, sender prefs, file links, and their error and permission paths.

Base: /tmp/d7a/base.sqlite with --var owner, member, ws, and --attachments data/attachments (the raw
messages and attachment blobs of the dev seed). The base ids below are its seeded mail (6 inbox threads,
one with an attachment, one with HTML). No step sends mail or fetches a remote image.

    python3 d7a-reading.py > d7a-reading.json
"""
import json

OWNER = {"authorization": "Bearer ${owner}"}
MEMBER = {"authorization": "Bearer ${member}"}
WS = "/api/v1/workspaces/${ws}/mail"
steps = []


def http(name, method, path, header=OWNER, body=None, capture=None):
    step = {"kind": "http", "name": name, "method": method, "path": path}
    if header is not None:
        step["header"] = header
    if body is not None:
        step["json"] = body
    if capture:
        step["capture"] = capture
    steps.append(step)


# Thread lists.
http("threads without session", "GET", f"{WS}/threads", header=None)
http("threads in unknown workspace", "GET", "/api/v1/workspaces/${unknown}/mail/threads")
http("threads bad workspace id", "GET", "/api/v1/workspaces/nope/mail/threads")
http("threads unified", "GET", f"{WS}/threads")
http("threads as member", "GET", f"{WS}/threads", header=MEMBER)
for folder in ["inbox", "archive", "spam", "trash", "nope"]:
    http(f"threads folder {folder}", "GET", f"{WS}/threads?folder={folder}")
http("threads dev mailbox", "GET", f"{WS}/threads?mailbox_id=${{dev_mailbox}}")
http("threads member mailbox as owner", "GET", f"{WS}/threads?mailbox_id=${{member_mailbox}}")
http("threads unknown mailbox", "GET", f"{WS}/threads?mailbox_id=${{unknown}}")
http("threads bad mailbox id", "GET", f"{WS}/threads?mailbox_id=nope")
http("threads bad label id", "GET", f"{WS}/threads?label_id=nope")
http("threads unknown label", "GET", f"{WS}/threads?label_id=${{unknown}}")
http("threads starred none", "GET", f"{WS}/threads?starred=true")
http("threads unread", "GET", f"{WS}/threads?unread=true")
http("threads sent", "GET", f"{WS}/threads?sent=true")
http("threads bad flag", "GET", f"{WS}/threads?starred=maybe")
for limit in ["0", "1", "100", "101", "-1", "x"]:
    http(f"threads limit {limit}", "GET", f"{WS}/threads?limit={limit}")
http("threads page 1", "GET", f"{WS}/threads?limit=2", capture={"cursor1": "/cursor"})
http("threads page 2", "GET", f"{WS}/threads?limit=2&cursor=${{cursor1}}", capture={"cursor2": "/cursor"})
http("threads page 3", "GET", f"{WS}/threads?limit=2&cursor=${{cursor2}}")
http("threads bad cursor", "GET", f"{WS}/threads?cursor=nope")

# A thread.
http("thread get", "GET", f"{WS}/threads/${{quarterly}}")
http("thread get html", "GET", f"{WS}/threads/${{newsletter}}")
http("thread get attachment", "GET", f"{WS}/threads/${{invoice}}")
http("thread get as member", "GET", f"{WS}/threads/${{quarterly}}", header=MEMBER)
http("thread get shared as member", "GET", f"{WS}/threads/${{support_thread}}", header=MEMBER)
http("thread get unknown", "GET", f"{WS}/threads/${{unknown}}")
http("thread get bad id", "GET", f"{WS}/threads/nope")

# Changes to a thread.
http("label create", "POST", "/api/v1/workspaces/${ws}/mail/labels", body={"name": "Reading", "color": "#336699"},
     capture={"label": "/id"})
http("patch read", "PATCH", f"{WS}/threads/${{quarterly}}", body={"read": True})
http("patch unread", "PATCH", f"{WS}/threads/${{demo}}", body={"read": False})
http("patch star", "PATCH", f"{WS}/threads/${{invoice}}", body={"starred": True})
http("patch add label", "PATCH", f"{WS}/threads/${{invoice}}", body={"add_labels": ["${label}"]})
http("patch unknown label", "PATCH", f"{WS}/threads/${{invoice}}", body={"add_labels": ["${unknown}"]})
http("patch bad label id", "PATCH", f"{WS}/threads/${{invoice}}", body={"add_labels": ["nope"]})
http("patch archive", "PATCH", f"{WS}/threads/${{newsletter}}", body={"folder": "archive"})
http("patch spam", "PATCH", f"{WS}/threads/${{demo}}", body={"folder": "spam"})
http("patch trash", "PATCH", f"{WS}/threads/${{welcome}}", body={"folder": "trash"}, header=MEMBER)
http("patch bad folder", "PATCH", f"{WS}/threads/${{demo}}", body={"folder": "nope"})
http("patch bad body", "PATCH", f"{WS}/threads/${{demo}}", body={"read": "yes"})
http("patch empty", "PATCH", f"{WS}/threads/${{demo}}", body={})
http("patch not a reader", "PATCH", f"{WS}/threads/${{welcome}}", body={"read": True})
http("patch unknown", "PATCH", f"{WS}/threads/${{unknown}}", body={"read": True})
http("threads label", "GET", f"{WS}/threads?label_id=${{label}}")
http("threads starred", "GET", f"{WS}/threads?starred=true")
http("threads archive after", "GET", f"{WS}/threads?folder=archive")
http("threads spam after", "GET", f"{WS}/threads?folder=spam")
http("threads trash as member", "GET", f"{WS}/threads?folder=trash", header=MEMBER)
http("patch restore", "PATCH", f"{WS}/threads/${{welcome}}", body={"restore": True}, header=MEMBER)
http("patch remove label", "PATCH", f"{WS}/threads/${{invoice}}", body={"remove_labels": ["${label}"]})

# Many threads.
http("bulk read", "POST", f"{WS}/threads/bulk", body={"ids": ["${quarterly}", "${invoice}", "${welcome}"],
                                                     "read": True})
http("bulk star and label", "POST", f"{WS}/threads/bulk",
     body={"ids": ["${quarterly}", "${support_thread}"], "starred": True, "add_labels": ["${label}"]})
http("bulk inbox", "POST", f"{WS}/threads/bulk", body={"ids": ["${newsletter}", "${demo}"], "folder": "inbox"})
http("bulk empty ids", "POST", f"{WS}/threads/bulk", body={"ids": [], "read": True})
http("bulk bad id", "POST", f"{WS}/threads/bulk", body={"ids": ["nope"], "read": True})
http("bulk no ids", "POST", f"{WS}/threads/bulk", body={"read": True})
http("bulk too many", "POST", f"{WS}/threads/bulk", body={"ids": ["${unknown}"] * 101, "read": True})
http("bulk unknown only", "POST", f"{WS}/threads/bulk", body={"ids": ["${unknown}"], "read": False})
http("bulk as member", "POST", f"{WS}/threads/bulk", header=MEMBER,
     body={"ids": ["${quarterly}", "${welcome}"], "starred": True})

# Counts and me.
http("counts", "GET", f"{WS}/counts")
http("counts as member", "GET", f"{WS}/counts", header=MEMBER)
http("counts without session", "GET", f"{WS}/counts", header=None)
http("me", "GET", f"{WS}/me")
http("me as member", "GET", f"{WS}/me", header=MEMBER)
http("me in unknown workspace", "GET", "/api/v1/workspaces/${unknown}/mail/me")

# Search.
for name, q in [
    ("empty", ""),
    ("blank", "%20%20%20"),
    ("word", "report"),
    ("prefix", "quart"),
    ("two words", "quarterly%20draft"),
    ("quoted", "%22report%20draft%22"),
    ("from", "from%3Asam"),
    ("from address", "from%3Adana%40acme.example"),
    ("to", "to%3Asupport"),
    ("subject", "subject%3Ainvoice"),
    ("label", "label%3AReading"),
    ("label unknown", "label%3Anope"),
    ("in archive", "in%3Aarchive"),
    ("in inbox", "in%3Ainbox"),
    ("in sent", "in%3Asent"),
    ("in nope", "in%3Anope"),
    ("is unread", "is%3Aunread"),
    ("is starred", "is%3Astarred"),
    ("has attachment", "has%3Aattachment"),
    ("before", "before%3A2000-01-01"),
    ("after", "after%3A2000-01-01"),
    ("bad date", "after%3A2000-13-45"),
    ("operators and words", "from%3Asam%20sign"),
    ("punctuation", "%22%28%29%2A%3A%5E"),
    ("unicode", "%C3%A9t%C3%A9"),
]:
    http(f"search {name}", "GET", f"{WS}/search?q={q}")
http("search as member", "GET", f"{WS}/search?q=sign", header=MEMBER)
http("search member mail as owner", "GET", f"{WS}/search?q=welcome")
http("search page 1", "GET", f"{WS}/search?q=is%3Aunread&limit=1", capture={"scursor": "/cursor"})
http("search page 2", "GET", f"{WS}/search?q=is%3Aunread&limit=1&cursor=${{scursor}}")
http("search bad cursor", "GET", f"{WS}/search?q=report&cursor=nope")
http("search limit 0", "GET", f"{WS}/search?q=report&limit=0")
http("search without session", "GET", f"{WS}/search?q=report", header=None)

# Content: the view document, its parts, raw, attachments.
http("view-url", "POST", f"{WS}/messages/${{newsletter_message}}/view-url", body={"load_images": False},
     capture={"view": "/url|after:/api/v1/mail/content/"})
http("view-url images", "POST", f"{WS}/messages/${{newsletter_message}}/view-url", body={"load_images": True})
http("view-url attachment message", "POST", f"{WS}/messages/${{invoice_message}}/view-url", body={"load_images": False},
     capture={"view_invoice": "/url|after:/api/v1/mail/content/"})
http("view-url as member", "POST", f"{WS}/messages/${{invoice_message}}/view-url", body={"load_images": False}, header=MEMBER)
http("view-url unknown", "POST", f"{WS}/messages/${{unknown}}/view-url", body={"load_images": False})
http("view-url bad id", "POST", f"{WS}/messages/nope/view-url", body={"load_images": False})
http("view-url bad body", "POST", f"{WS}/messages/${{invoice_message}}/view-url", body={"load_images": 1})
http("view-url no body field", "POST", f"{WS}/messages/${{invoice_message}}/view-url", body={})
# The view document's script nonce is random: capturing it makes each side replace it by a placeholder.
NONCE = "header:content-security-policy|after:'nonce-|before:'"
http("content", "GET", "/api/v1/mail/content/${view}", header=None, capture={"nonce1": NONCE})
http("content invoice", "GET", "/api/v1/mail/content/${view_invoice}", header=None, capture={"nonce2": NONCE})
http("content bad token", "GET", "/api/v1/mail/content/nope", header=None)
http("content tampered token", "GET", "/api/v1/mail/content/${view}x", header=None)
http("part unknown", "GET", "/api/v1/mail/parts/${view_invoice}/${unknown}", header=None)
http("part bad token", "GET", "/api/v1/mail/parts/nope/${attachment}", header=None)
http("image without sig", "GET", "/api/v1/mail/image?u=https%3A%2F%2Fexample.com%2Fa.png", header=None)
http("raw", "GET", f"{WS}/messages/${{invoice_message}}/raw")
http("raw as member", "GET", f"{WS}/messages/${{invoice_message}}/raw", header=MEMBER)
http("raw unknown", "GET", f"{WS}/messages/${{unknown}}/raw")
http("raw without session", "GET", f"{WS}/messages/${{invoice_message}}/raw", header=None)
http("attachment", "GET", f"{WS}/attachments/${{attachment}}")
http("attachment as member", "GET", f"{WS}/attachments/${{attachment}}", header=MEMBER)
http("attachment unknown", "GET", f"{WS}/attachments/${{unknown}}")
http("attachment bad id", "GET", f"{WS}/attachments/nope")

# Sender prefs.
http("sender prefs on", "PUT", f"{WS}/sender-prefs", body={"address": "News@Updates.Example", "load_images": True})
http("view-url after pref", "POST", f"{WS}/messages/${{newsletter_message}}/view-url", body={"load_images": False})
http("thread after pref", "GET", f"{WS}/threads/${{newsletter}}")
http("sender prefs off", "PUT", f"{WS}/sender-prefs", body={"address": "news@updates.example", "load_images": False})
http("sender prefs bad address", "PUT", f"{WS}/sender-prefs", body={"address": "", "load_images": True})
http("sender prefs bad body", "PUT", f"{WS}/sender-prefs", body={"address": "a@b.example"})
http("sender prefs without session", "PUT", f"{WS}/sender-prefs", header=None,
     body={"address": "a@b.example", "load_images": True})

# File links.
http("file link unknown", "GET", "/mail/f/nope", header=None)
http("file link revoke unknown", "POST",
     f"{WS}/threads/${{invoice}}/messages/${{invoice_message}}/file-links/${{unknown}}/revoke")
http("file link revoke bad id", "POST",
     f"{WS}/threads/${{invoice}}/messages/${{invoice_message}}/file-links/nope/revoke")

scenario = {
    "version": 1,
    "name": "d7a-reading",
    "description": __doc__.split("\n\n")[0].replace("\n", " "),
    "origin": "http://127.0.0.1:8888",
    "vars": {
        "dev_mailbox": "01a23dc1-aafa-7777-9b30-ef4ce6338fa3",
        "member_mailbox": "01a23dc1-aafc-74f0-9abf-b266a912025f",
        "support_mailbox": "01a23dc1-aaff-77a8-a3ff-45ff1eb1bfca",
        "support_thread": "01a23dc1-ab4f-7721-bc1a-ca50836b29cc",
        "welcome": "01a23dc1-ab43-71d5-836d-8ade3c8687b5",
        "demo": "01a23dc1-ab38-73ba-b736-338069cc49d7",
        "quarterly": "01a23dc1-ab20-7100-a30b-b2c8485da23a",
        "invoice": "01a23dc1-ab16-71d2-9328-29d9c0fff7a9",
        "invoice_message": "01a23dc1-ab16-71d2-9328-29d7f7dd0dec",
        "attachment": "01a23dc1-ab16-71d2-9328-29d8fc2f9760",
        "newsletter": "01a23dc1-ab0b-70d8-b93b-aceb78fa3c8c",
        "newsletter_message": "01a23dc1-ab0a-75b1-b98e-23b0b3e8b539",
        "unknown": "01a23dc1-0000-7000-8000-000000000000",
    },
    "steps": steps,
}
print(json.dumps(scenario, indent=1, ensure_ascii=False))
