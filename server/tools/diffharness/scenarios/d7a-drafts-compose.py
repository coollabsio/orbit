import json, base64, sys
W = "/api/v1/workspaces/${ws}/mail"
OTHER = "/api/v1/workspaces/0190f0f0-0000-7000-8000-000000000000/mail"
steps = []
def http(name, method, path, who="owner", json_body=None, text=None, multipart=None, capture=None, header=None):
    s = {"kind": "http", "method": method, "path": path, "name": name}
    h = dict(header or {})
    if who:
        h["authorization"] = "Bearer ${%s}" % who
    if h:
        s["header"] = h
    if json_body is not None:
        s["json"] = json_body
    if text is not None:
        s["text"] = text
    if multipart is not None:
        s["multipart"] = multipart
    if capture:
        s["capture"] = capture
    steps.append(s)
def part(name, filename=None, ctype=None, text=None, binary=None):
    p = {"name": name}
    if filename is not None: p["filename"] = filename
    if ctype: p["content_type"] = ctype
    if text is not None: p["text"] = text
    if binary is not None: p["binary"] = base64.b64encode(binary).decode()
    return p
PNG = bytes.fromhex("89504e470d0a1a0a0000000d4948445200000001000000010806000000"
                    "1f15c4890000000d49444154789c6360000002000154a24f5d0000000049454e44ae426082")

# Ids the scenario works with.
http("owner from addresses", "GET", W + "/from-addresses",
     capture={"dev_addr": "/0/address_id", "dev_box": "/0/mailbox_id", "support_addr": "/1/address_id",
              "support_box": "/1/mailbox_id"})
http("member from addresses", "GET", W + "/from-addresses", who="member", capture={"member_addr": "/0/address_id"})
http("support thread", "GET", W + "/threads?mailbox_id=${support_box}", capture={"support_thread": "/items/0/id"})
http("dev thread", "GET", W + "/threads?mailbox_id=${dev_box}", capture={"dev_thread": "/items/0/id"})

# Session, ids and bodies.
http("drafts without session", "GET", W + "/drafts", who=None)
http("create bad JSON without session", "POST", W + "/drafts", who=None, text="{", header={"content-type": "application/json"})
http("drafts bad workspace id", "GET", "/api/v1/workspaces/nope/mail/drafts")
http("drafts other workspace", "GET", OTHER + "/drafts")
http("drafts unknown query", "GET", W + "/drafts?x=1")
http("drafts bad mailbox id", "GET", W + "/drafts?mailbox_id=nope")
http("create unknown mode", "POST", W + "/drafts", json_body={"mode": "draft"})
http("create without mode", "POST", W + "/drafts", json_body={"subject": "x"})
http("create unknown field", "POST", W + "/drafts", json_body={"mode": "new", "x": 1})
http("create bad thread id", "POST", W + "/drafts", json_body={"mode": "reply", "thread_id": "nope"})
http("create bad from id", "POST", W + "/drafts", json_body={"mode": "new", "from_address_id": "nope"})
http("create new without from", "POST", W + "/drafts", json_body={"mode": "new"})
http("create new with parent", "POST", W + "/drafts",
     json_body={"mode": "new", "from_address_id": "${dev_addr}", "parent_message_id": "${dev_thread}"})
http("member creates as owner's address", "POST", W + "/drafts", who="member",
     json_body={"mode": "new", "from_address_id": "${dev_addr}"})
http("create subject with control", "POST", W + "/drafts",
     json_body={"mode": "new", "from_address_id": "${dev_addr}", "subject": "a\u0007b"})
http("create too many recipients", "POST", W + "/drafts",
     json_body={"mode": "new", "from_address_id": "${dev_addr}", "to": ["a@b.test"] * 101})

# A new message.
http("create new draft", "POST", W + "/drafts",
     json_body={"mode": "new", "from_address_id": "${dev_addr}", "to": [" Ann@Example.test ", ""],
                "subject": "  Hello  ", "body_html": "<p>a</p><script>x()</script><img src=\"cid:x\">"},
     capture={"d1": "/id"})
http("get draft", "GET", W + "/drafts/${d1}")
http("member gets owner's draft", "GET", W + "/drafts/${d1}", who="member")
http("get bad draft id", "GET", W + "/drafts/nope")
http("get missing draft", "GET", W + "/drafts/0190f0f0-0000-7000-8000-000000000000")
http("update draft", "PATCH", W + "/drafts/${d1}", json_body={"version": 1, "subject": "Changed", "cc": ["c@d.test"]})
http("update stale version", "PATCH", W + "/drafts/${d1}", json_body={"version": 1, "subject": "Again"})
http("update without version", "PATCH", W + "/drafts/${d1}", json_body={"subject": "x"})
http("update version as text", "PATCH", W + "/drafts/${d1}", json_body={"version": "2"})
http("update bad from id", "PATCH", W + "/drafts/${d1}", json_body={"version": 2, "from_address_id": "nope"})
http("update mode of a new draft", "PATCH", W + "/drafts/${d1}", json_body={"version": 2, "mode": "reply"})
http("update to with control", "PATCH", W + "/drafts/${d1}", json_body={"version": 2, "to": ["a\u0001@b.test"]})
http("update by member", "PATCH", W + "/drafts/${d1}", who="member", json_body={"version": 2})
http("update from to support", "PATCH", W + "/drafts/${d1}", json_body={"version": 2, "from_address_id": "${support_addr}"})
http("check draft", "POST", W + "/drafts/${d1}/check")
http("check by member", "POST", W + "/drafts/${d1}/check", who="member")

# Files.
http("upload file", "POST", W + "/drafts/${d1}/files",
     multipart=[part("note", text="ignored"), part("file", "Bericht über Q1.txt", "text/plain", "hello world")],
     capture={"f1": "/id"})
http("upload inline image", "POST", W + "/drafts/${d1}/files?inline=true",
     multipart=[part("file", "dot.png", "image/png", binary=PNG)], capture={"f2": "/id"})
http("get file", "GET", W + "/drafts/${d1}/files/${f1}")
http("get inline image", "GET", W + "/drafts/${d1}/files/${f2}")
http("get file by member", "GET", W + "/drafts/${d1}/files/${f1}", who="member")
http("get file bad id", "GET", W + "/drafts/${d1}/files/nope")
http("file as link", "PATCH", W + "/drafts/${d1}/files/${f1}", json_body={"as_link": True})
http("inline image as link", "PATCH", W + "/drafts/${d1}/files/${f2}", json_body={"as_link": True})
http("file as link without field", "PATCH", W + "/drafts/${d1}/files/${f1}", json_body={})
http("file as link by member", "PATCH", W + "/drafts/${d1}/files/${f1}", who="member", json_body={"as_link": False})
http("draft with files", "GET", W + "/drafts/${d1}")
http("delete file", "DELETE", W + "/drafts/${d1}/files/${f1}")
http("delete file again", "DELETE", W + "/drafts/${d1}/files/${f1}")

# A reply on the shared mailbox.
http("reply", "POST", W + "/drafts", json_body={"mode": "reply", "thread_id": "${support_thread}"}, capture={"d2": "/id"})
http("reply again", "POST", W + "/drafts", json_body={"mode": "reply", "thread_id": "${support_thread}"})
http("reply all changes the mode", "POST", W + "/drafts", json_body={"mode": "reply_all", "thread_id": "${support_thread}"})
http("forward changes the mode", "POST", W + "/drafts", json_body={"mode": "forward", "thread_id": "${support_thread}"})
http("mode change by patch", "PATCH", W + "/drafts/${d2}", json_body={"version": 3, "mode": "forward_attached"})
http("patch to mode new", "PATCH", W + "/drafts/${d2}", json_body={"version": 4, "mode": "new"})
http("reply from another mailbox", "PATCH", W + "/drafts/${d2}", json_body={"version": 4, "from_address_id": "${dev_addr}"})
http("member replies on the same thread", "POST", W + "/drafts", who="member",
     json_body={"mode": "reply_all", "thread_id": "${support_thread}"})
http("member replies on owner's thread", "POST", W + "/drafts", who="member",
     json_body={"mode": "reply", "thread_id": "${dev_thread}"})
http("reply with mode new", "POST", W + "/drafts", json_body={"mode": "new", "thread_id": "${support_thread}"})
http("reply with parent of another thread", "POST", W + "/drafts",
     json_body={"mode": "reply", "thread_id": "${dev_thread}", "parent_message_id": "0190f0f0-0000-7000-8000-000000000000"})
http("list drafts", "GET", W + "/drafts")
http("list drafts of support", "GET", W + "/drafts?mailbox_id=${support_box}")
http("member list drafts", "GET", W + "/drafts", who="member")
http("delete draft by member", "DELETE", W + "/drafts/${d1}", who="member")
http("delete draft", "DELETE", W + "/drafts/${d1}")
http("get deleted draft", "GET", W + "/drafts/${d1}")
http("delete reply", "DELETE", W + "/drafts/${d2}")

# From addresses.
http("from addresses of thread", "GET", W + "/from-addresses?thread_id=${support_thread}")
http("from addresses bad thread", "GET", W + "/from-addresses?thread_id=nope")
http("member from addresses of owner's thread", "GET", W + "/from-addresses?thread_id=${dev_thread}", who="member")
http("from addresses unknown query", "GET", W + "/from-addresses?x=1")
http("from addresses without session", "GET", W + "/from-addresses", who=None)
http("from addresses other workspace", "GET", OTHER + "/from-addresses")

# Signatures.
http("signature none", "GET", W + "/signatures/${support_addr}")
http("put signature", "PUT", W + "/signatures/${support_addr}", json_body={"body_html": "<b>Dev</b><script>x</script>"})
http("signature set", "GET", W + "/signatures/${support_addr}")
http("from addresses with signature", "GET", W + "/from-addresses")
http("member signature of the shared address", "GET", W + "/signatures/${support_addr}", who="member")
http("member puts signature on owner's address", "PUT", W + "/signatures/${dev_addr}", who="member", json_body={"body_html": "x"})
http("put signature without body", "PUT", W + "/signatures/${support_addr}", json_body={})
http("signature bad id", "GET", W + "/signatures/nope")
http("delete signature", "DELETE", W + "/signatures/${support_addr}")
http("delete signature of owner's address by member", "DELETE", W + "/signatures/${dev_addr}", who="member")

# Snippets.
http("snippets empty", "GET", W + "/snippets")
http("create snippet", "POST", W + "/snippets", json_body={"name": " beta ", "body_html": "<p>b</p><script>x</script>"}, capture={"s1": "/id"})
http("create snippet without body", "POST", W + "/snippets", json_body={"name": "Alpha"})
http("create snippet empty name", "POST", W + "/snippets", json_body={"name": "  "})
http("create snippet without name", "POST", W + "/snippets", json_body={"body_html": "x"})
http("create snippet long name", "POST", W + "/snippets", json_body={"name": "x" * 81})
http("snippets by name", "GET", W + "/snippets")
http("member snippets", "GET", W + "/snippets", who="member")
http("rename snippet", "PATCH", W + "/snippets/${s1}", json_body={"name": "Gamma"})
http("member renames snippet", "PATCH", W + "/snippets/${s1}", who="member", json_body={"name": "x"})
http("rename snippet bad id", "PATCH", W + "/snippets/nope", json_body={"name": "x"})
http("rename snippet unknown field", "PATCH", W + "/snippets/${s1}", json_body={"title": "x"})
http("delete snippet by member", "DELETE", W + "/snippets/${s1}", who="member")
http("delete snippet", "DELETE", W + "/snippets/${s1}")
http("delete snippet again", "DELETE", W + "/snippets/${s1}")

# Settings.
http("settings default", "GET", W + "/settings/me")
http("settings bad delay", "PUT", W + "/settings/me", json_body={"undo_send_seconds": 7})
http("settings delay as text", "PUT", W + "/settings/me", json_body={"undo_send_seconds": "20"})
http("settings set", "PUT", W + "/settings/me", json_body={"undo_send_seconds": 20})
http("settings changed", "GET", W + "/settings/me")
http("member settings", "GET", W + "/settings/me", who="member")
http("settings without session", "GET", W + "/settings/me", who=None)

# Contacts.
http("contacts", "GET", W + "/contacts")
http("contacts query", "GET", W + "/contacts?q=sam")
http("contacts unknown query", "GET", W + "/contacts?q=a&x=1")
http("contacts without session", "GET", W + "/contacts", who=None)
http("delete contact", "DELETE", W + "/contacts/sam%40customer.example")
http("contacts after delete", "GET", W + "/contacts?q=sam")

# Upload errors, on a draft of their own.
http("upload target draft", "POST", W + "/drafts", json_body={"mode": "new", "from_address_id": "${dev_addr}"},
     capture={"d3": "/id"})
http("upload without session", "POST", W + "/drafts/${d3}/files", who=None,
     multipart=[part("file", "a.txt", "text/plain", "hello")])
http("upload by member", "POST", W + "/drafts/${d3}/files", who="member",
     multipart=[part("file", "a.txt", "text/plain", "hello")])
http("upload bad inline query", "POST", W + "/drafts/${d3}/files?inline=yes",
     multipart=[part("file", "a.txt", "text/plain", "hello")])
http("upload JSON body", "POST", W + "/drafts/${d3}/files", json_body={"file": "x"})
http("upload text field only", "POST", W + "/drafts/${d3}/files", multipart=[part("note", text="x")])
http("upload inline text", "POST", W + "/drafts/${d3}/files?inline=true",
     multipart=[part("file", "a.txt", "text/plain", "hello")])
http("upload two files", "POST", W + "/drafts/${d3}/files",
     multipart=[part("file", "a.txt", "text/plain", "a"), part("file", "b.txt", "text/plain", "b")])

json.dump({"version": 1, "name": "d7a-drafts-compose",
           "description": "Hand-written (D7a S3a): mail drafts and their files, from addresses, signatures, snippets, member settings and contacts, with session, id, body, permission and conflict errors. Base: /tmp/d7a/base.sqlite (dev seed with mail, sessions owner and member).",
           "origin": "http://127.0.0.1:8888",
           "vars": {"owner": "owner-token", "member": "member-token", "ws": "workspace-id"},
           "steps": steps}, sys.stdout, indent=1, ensure_ascii=False)
print()
