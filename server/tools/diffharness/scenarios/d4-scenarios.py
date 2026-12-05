#!/usr/bin/env python3
"""Writes the hand-written D4 scenarios (pages, comments, page files, export errors, collab socket errors).

Base: d4-prep.sh (sqlite or pg); its vars include member_id. Every scenario makes its own pages; page versions start at 0 and are counted
here, so every write names the version it expects.

    python3 d4-scenarios.py DIR     # writes DIR/d4-pages.json, d4-comments.json, d4-files.json,
                                    # d4-export-errors.json, d4-collab-socket.json
"""
import base64
import json
import os
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
MEMBER = {"authorization": "Bearer ${tok_member}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
GUEST = {"authorization": "Bearer ${tok_guest}"}
OUTSIDER = {"authorization": "Bearer ${tok_outsider}"}
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row has
SEED = "01a23dc1-0000-7000-8000-00000000d4e1"  # d4-prep.sh's page, last changed long ago
WS = "/api/v1/workspaces/${ws}"
PAGES = WS + "/pages"
ORIGIN = "http://127.0.0.1:8888"


class Scenario:
    def __init__(self, name, description):
        self.name, self.description, self.steps, self.versions = name, description, [], {}

    def http(self, method, path, header=OWNER, body=None, capture=None, text=None, multipart=None):
        step = {"kind": "http", "method": method, "path": path}
        if header is not None:
            step["header"] = dict(header)
        if body is not None:
            step["json"] = body
        if text is not None:
            step["text"] = text
            step.setdefault("header", {})["content-type"] = "application/json"
        if multipart is not None:
            step["multipart"] = multipart
        if capture:
            step["capture"] = capture
        self.steps.append(step)

    def roles(self, method, path, body=None, who=(MEMBER, ADMIN, GUEST, OUTSIDER, None)):
        for header in who:
            self.http(method, path, header=header, body=body)

    def create(self, name, header=OWNER, **body):
        self.http("POST", PAGES, header=header, body=body, capture={name: "/id"})
        self.versions[name] = 0

    def page(self, name):
        return PAGES + "/${%s}" % name

    def patch(self, name, header=OWNER, bump=True, **changes):
        body = {"expected_version": self.versions[name]}
        body.update(changes)
        self.http("PATCH", self.page(name), header=header, body=body)
        if bump:
            self.versions[name] += 1

    def write(self, directory):
        scenario = {"version": 1, "name": self.name, "description": self.description, "origin": ORIGIN,
                    "steps": self.steps}
        with open(os.path.join(directory, self.name + ".json"), "w") as out:
            json.dump(scenario, out, indent=1, ensure_ascii=False)
            out.write("\n")


def paragraph(text, block_id=None):
    block = {"type": "paragraph", "props": {}, "content": [{"type": "text", "text": text, "styles": {}}],
             "children": []}
    if block_id:
        block["id"] = block_id
    return block


def pages():
    s = Scenario("d4-pages", "Hand-written: page CRUD, tree order, moves, conflicts, trash, search, purge, "
                 "duplicate, favorites, recent, lock, versions, private pages, with every role. Base: d4-prep.sh.")
    s.http("GET", WS + "/teamspaces", capture={"team": "/items/0/id"})
    s.create("root", title="D4 Root", icon="🚀")
    s.create("child", title="D4 Child", parent_id="${root}")
    s.create("second", title="D4 Second", position=0)
    s.create("grand", title="D4 Grand", parent_id="${child}")
    s.http("GET", PAGES)
    s.roles("GET", s.page("root"))
    s.roles("GET", PAGES)
    s.http("GET", s.page("root") + "/descendants")
    # Validation and malformed input.
    for body in [{"title": "x" * 501}, {"position": -1}, {"kind": "folder"}, {"unknown": 1}, {"parent_id": "nope"},
                 {"parent_id": MISSING}, {"teamspace_id": "nope"}, {"teamspace_id": MISSING},
                 {"private": True, "teamspace_id": "${team}"}, {"title": None}, {"kind": "database", "title": "D4 DB"}]:
        s.http("POST", PAGES, body=body)
    s.http("POST", PAGES, text="{not json")
    s.http("POST", PAGES, header={**OWNER, "content-type": "text/plain"}, text='{"title":"x"}')
    s.roles("POST", PAGES, body={"title": "D4 by role"}, who=(GUEST, OUTSIDER, None))
    # Updates: content, cover, layout, conflicts.
    s.patch("root", title="D4 Root renamed", content=[paragraph("hello launch plan", "b1")],
            cover_position="50,12.5", full_width=True)
    s.patch("root", header=MEMBER, full_width=False)
    s.http("PATCH", s.page("root"), body={"expected_version": 0, "title": "stale"})
    for change in [{"content": {}}, {"cover_url": "ftp://x"}, {"cover_url": "/api/v1/workspaces/x"},
                   {"cover_position": "101,0"}, {"cover_position": ".5,1"}, {"icon": "x" * 300},
                   {"cover_url": "https://example.com/a.png"}]:
        body = {"expected_version": s.versions["root"]}
        body.update(change)
        s.http("PATCH", s.page("root"), body=body)
    s.versions["root"] += 1  # the valid cover_url
    s.http("PATCH", s.page("root"), body={"expected_version": s.versions["root"], "cover_url": None, "icon": None})
    s.versions["root"] += 1
    s.http("GET", s.page("root"))
    s.roles("PATCH", s.page("root"), body={"expected_version": s.versions["root"], "title": "x"},
            who=(GUEST, OUTSIDER, None))
    # Moves.
    s.http("POST", s.page("second") + "/move", body={"expected_version": 0, "parent_id": "${root}", "position": 0})
    s.versions["second"] += 1
    s.http("POST", s.page("root") + "/move", body={"expected_version": s.versions["root"], "parent_id": "${grand}",
                                                   "position": 0})
    s.http("POST", s.page("root") + "/move", body={"expected_version": s.versions["root"], "parent_id": "${root}",
                                                   "position": 0})
    s.http("POST", s.page("child") + "/move", body={"expected_version": 0, "parent_id": None, "position": 0,
                                                    "dry_run": True})
    s.http("POST", s.page("child") + "/move", body={"expected_version": 0, "position": 0})
    s.http("POST", s.page("child") + "/move", body={"expected_version": 0, "parent_id": None, "position": 99})
    s.versions["child"] += 1
    s.http("GET", PAGES)
    # Private pages.
    s.create("mine", header=MEMBER, title="D4 Member private", private=True)
    s.create("mine_sub", header=MEMBER, title="D4 Member private sub", parent_id="${mine}")
    s.roles("GET", s.page("mine"), who=(OWNER, ADMIN, MEMBER))
    s.http("POST", PAGES, header=MEMBER, body={"title": "x", "parent_id": "${mine}", "private": False})
    s.http("POST", s.page("child") + "/move", header=MEMBER,
           body={"expected_version": s.versions["child"], "parent_id": None, "private": True, "position": 0})
    s.create("members", header=MEMBER, title="D4 Member shared")
    s.http("POST", s.page("members") + "/move", header=MEMBER,
           body={"expected_version": 0, "parent_id": None, "private": True, "position": 0})
    s.versions["members"] += 1
    s.http("POST", s.page("members") + "/move", header=MEMBER,
           body={"expected_version": s.versions["members"], "parent_id": None, "teamspace_id": "${team}",
                 "position": 0})
    s.versions["members"] += 1
    # Search.
    s.http("GET", PAGES + "/search?q=launch")
    s.http("GET", PAGES + "/search?q=D4%20Ro")
    s.http("GET", PAGES + "/search?q=private", header=OWNER)
    s.http("GET", PAGES + "/search?q=private", header=MEMBER)
    s.http("GET", PAGES + "/search?q=%22%20*")
    s.http("GET", PAGES + "/search?q=" + "x" * 201)
    s.http("GET", PAGES + "/search")
    # Favorites and recent.
    for name in ["root", "second", "child", "root"]:
        s.http("PUT", s.page(name) + "/favorite")
    s.http("GET", PAGES + "/favorites")
    s.http("POST", PAGES + "/favorites/${child}/move", body={"position": 0})
    s.http("POST", PAGES + "/favorites/${grand}/move", body={"position": 0})
    s.http("POST", PAGES + "/favorites/${child}/move", body={"position": -1})
    s.http("DELETE", s.page("second") + "/favorite")
    s.http("DELETE", s.page("second") + "/favorite")
    s.http("GET", PAGES + "/favorites", header=MEMBER)
    for name in ["root", "child", "root"]:
        s.http("POST", s.page(name) + "/visit")
    s.http("GET", PAGES + "/recent")
    s.http("GET", PAGES + "/recent?limit=1")
    s.http("GET", PAGES + "/recent?limit=51")
    # Lock.
    s.http("POST", s.page("grand") + "/lock", header=MEMBER, body={"locked": True})
    s.versions["grand"] += 1
    s.http("POST", s.page("grand") + "/lock", header=MEMBER, body={"locked": True})
    s.patch("grand", bump=False, title="locked")
    s.patch("grand", full_width=True)
    s.http("POST", s.page("grand") + "/lock", header=GUEST, body={"locked": False})
    s.http("POST", s.page("grand") + "/lock", body={"locked": False})
    s.versions["grand"] += 1
    # Versions: an edit of a page last changed over 10 minutes ago stores its previous state (a seed page), and a
    # restore stores the state before it.
    seed = PAGES + "/" + SEED
    s.http("GET", seed + "/versions")
    s.http("PATCH", seed, body={"expected_version": 0, "content": [paragraph("D4 edit")]})
    s.http("GET", seed + "/versions", capture={"v_first": "/items/0/id"})
    s.http("GET", seed + "/versions?limit=1")
    s.http("GET", seed + "/versions?limit=0")
    s.http("GET", seed + "/versions?cursor=nope")
    s.http("GET", seed + "/versions/${v_first}")
    s.http("GET", seed + "/versions/" + MISSING)
    s.http("GET", s.page("grand") + "/versions/${v_first}")
    s.http("POST", seed + "/versions/${v_first}/restore", body={"expected_version": 0})
    s.http("POST", seed + "/versions/${v_first}/restore", body={"expected_version": 1})
    s.http("GET", seed + "/versions")
    s.http("GET", seed)
    # Duplicate.
    s.http("POST", s.page("root") + "/duplicate", header=MEMBER, body={"include_children": True},
           capture={"copy": "/id"})
    s.http("POST", s.page("root") + "/duplicate", body={})
    s.http("POST", s.page("mine") + "/duplicate", body={})
    s.http("GET", PAGES)
    # Trash, restore, purge, empty.
    s.create("target", title="D4 Target")
    s.create("linking", title="D4 Linking")
    s.patch("linking", content=[{"id": "p", "type": "page", "props": {"pageId": "${target}"}, "content": [],
                                 "children": []}, paragraph("kept", "k")])
    s.http("DELETE", s.page("target") + "?expected_version=0")
    s.versions["target"] += 1
    s.http("GET", s.page("linking"))
    s.http("DELETE", s.page("root") + "?expected_version=0")
    s.http("DELETE", s.page("root") + "?expected_version=%d" % s.versions["root"])
    s.versions["root"] += 1
    s.http("GET", PAGES + "/trash")
    s.http("GET", PAGES + "/trash", header=MEMBER)
    s.http("GET", PAGES + "/trash/${root}", header=MEMBER)
    s.http("GET", s.page("child"))
    s.http("POST", s.page("root") + "/restore", body={"expected_version": s.versions["root"]})
    s.versions["root"] += 1
    s.http("GET", PAGES)
    s.http("DELETE", s.page("target") + "/permanent?expected_version=%d" % s.versions["target"], header=MEMBER)
    s.http("DELETE", s.page("linking") + "/permanent?expected_version=0")
    s.http("DELETE", s.page("target") + "/permanent?expected_version=%d" % s.versions["target"], header=ADMIN)
    s.http("DELETE", s.page("mine") + "?expected_version=0", header=MEMBER)
    s.http("POST", PAGES + "/trash/empty", header=MEMBER)
    s.http("POST", PAGES + "/trash/empty", header=GUEST)
    s.http("GET", PAGES + "/trash")
    return s


def comments():
    s = Scenario("d4-comments", "Hand-written: page comment threads, replies, edits, deletes, resolve, mentions "
                 "and notifications, hidden pages, invalid bodies. Base: d4-prep.sh.")
    s.create("page", title="D4 Comments")
    s.create("private", title="D4 Private comments", private=True)
    threads = s.page("page") + "/threads"

    def body(text, mention=None):
        content = [{"type": "text", "text": text, "styles": {"bold": True, "evil": True}}]
        if mention:
            content.append({"type": "mention", "props": {"userId": mention, "name": "Member"}})
        content.append({"type": "link", "href": "javascript:alert(1)", "content": [{"type": "text", "text": " x"}]})
        return [{"id": "c1", "type": "paragraph", "props": {"textColor": "red", "x": "y"}, "content": content},
                {"type": "heading", "content": "dropped"}]

    s.http("POST", threads, body={"body": body("First", "${member_id}"), "quote": "  the plan  "},
           capture={"t1": "/id", "c1": "/comments/0/id"})
    s.http("POST", threads + "/${t1}/comments", header=MEMBER, body={"body": body("Reply")},
           capture={"c2": "/id"})
    s.http("PATCH", threads + "/${t1}/comments/${c1}", header=MEMBER, body={"body": body("hijack")})
    s.http("PATCH", threads + "/${t1}/comments/${c1}", body={"body": body("First edited", "${member_id}")})
    s.http("POST", threads + "/${t1}/resolve", header=MEMBER)
    s.http("POST", threads + "/${t1}/resolve")
    s.http("POST", threads + "/${t1}/reopen")
    s.http("GET", threads, header=ADMIN)
    for bad in [{"body": []}, {"body": None}, {"body": [paragraph("   ")]}, {},
                {"body": [{"type": "paragraph", "content": [{"type": "mention", "props": {"userId": "nope"}}]}]},
                {"body": [paragraph("x")], "quote": None}, {"body": [paragraph("x")], "extra": 1},
                {"body": [paragraph("x" * 10001)]}]:
        s.http("POST", threads, body=bad)
    s.http("POST", threads, body={"body": "x" * (130 * 1024)})
    s.roles("GET", s.page("private") + "/threads", who=(MEMBER, GUEST, OUTSIDER, None))
    s.http("POST", s.page("private") + "/threads", body={"body": [paragraph("note")], "quote": "q" * 1200},
           capture={"tp": "/id"})
    s.http("POST", s.page("page") + "/threads/${tp}/resolve")
    s.http("POST", threads + "/nope/resolve")
    s.http("POST", threads + "/" + MISSING + "/resolve")
    s.http("DELETE", threads + "/${t1}", header=MEMBER)
    s.http("DELETE", threads + "/${t1}")
    s.http("DELETE", threads + "/${t1}/comments/${c2}", header=MEMBER)
    s.http("GET", threads)
    s.http("DELETE", threads + "/${t1}", header=ADMIN)
    s.http("POST", threads, header=MEMBER, body={"body": [paragraph("solo")]}, capture={"t2": "/id",
                                                                                         "c3": "/comments/0/id"})
    s.http("DELETE", threads + "/${t2}/comments/${c3}", header=MEMBER)
    s.http("GET", threads)
    s.http("DELETE", s.page("page") + "?expected_version=0")
    s.http("GET", threads)
    return s


PNG = base64.b64decode("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR4nGP4DwABAQEABRjYTgAAAABJRU5ErkJggg==")


def files():
    s = Scenario("d4-files", "Hand-written: page file upload and download, with every error. Base: d4-prep.sh.")
    s.create("page", title="D4 Files")
    files_path = s.page("page") + "/files"
    png = base64.b64encode(PNG).decode()
    s.http("POST", files_path, multipart=[{"name": "file", "filename": "shot one.png", "content_type": "image/png",
                                           "binary": png}], capture={"url": "/url", "file": "/id"})
    s.http("GET", files_path + "/${file}")
    s.http("GET", files_path + "/${file}", header=MEMBER)
    s.roles("GET", files_path + "/${file}", who=(GUEST, OUTSIDER, None))
    s.http("GET", files_path + "/" + MISSING)
    s.http("GET", files_path + "/nope")
    s.http("POST", files_path, multipart=[{"name": "other", "filename": "a.txt", "text": "x"}])
    s.http("POST", files_path, multipart=[{"name": "file", "filename": "a.txt", "text": "x"},
                                          {"name": "file", "filename": "b.txt", "text": "y"}])
    s.http("POST", files_path, multipart=[{"name": "file", "filename": "../", "text": "x"}])
    s.http("POST", files_path, multipart=[{"name": "file", "filename": "notes.txt", "content_type": "text/plain",
                                           "text": "plain text"}], capture={"txt": "/id"})
    s.http("GET", files_path + "/${txt}")
    s.roles("POST", files_path, who=(GUEST, OUTSIDER, None))
    s.http("POST", s.page("page") + "/lock", body={"locked": True})
    s.http("POST", files_path, multipart=[{"name": "file", "filename": "locked.txt", "text": "x"}])
    s.http("GET", files_path + "/${file}")
    s.http("DELETE", s.page("page") + "?expected_version=1")
    s.http("GET", files_path + "/${file}")
    return s


def export_errors():
    s = Scenario("d4-export-errors", "Hand-written: page export errors (the ZIP bodies are compared by "
                 "d4-export-compare.py). Base: d4-prep.sh.")
    s.create("page", title="D4 Export")
    s.create("private", header=MEMBER, title="D4 Export private", private=True)
    export = s.page("page") + "/export"
    for query in ["", "?format=pdf", "?format=markdown&children=maybe", "?format=markdown&x=1",
                  "?format=markdown&format=markdown"]:
        s.http("GET", export + query)
    s.roles("GET", export + "?format=markdown", who=(GUEST, OUTSIDER, None))
    s.http("GET", s.page("private") + "/export?format=markdown")
    s.http("GET", PAGES + "/" + MISSING + "/export?format=markdown")
    s.http("GET", PAGES + "/nope/export?format=markdown")
    s.http("DELETE", s.page("page") + "?expected_version=0")
    s.http("GET", export + "?format=markdown")
    return s


def binary(data):
    return base64.b64encode(bytes(data)).decode()


def collab_socket():
    s = Scenario("d4-collab-socket", "Hand-written: the page collab socket: sync of a stored page, and the "
                 "rejections before and after the upgrade. Base: d4-prep.sh.")
    s.create("page", title="D4 Collab")
    s.patch("page", content=[paragraph("stored text", "b1")])
    s.http("GET", s.page("page"), capture={"epoch": "/collab_epoch"})
    socket = s.page("page") + "/collab"
    browser = {**OWNER, "origin": ORIGIN}

    def ws(kind, conn, **extra):
        step = {"kind": kind, "conn": conn}
        step.update(extra)
        s.steps.append(step)

    # A full sync: the server's step 1, our empty state vector, its step 2 with the stored document.
    ws("ws_open", "ok", path=socket + "?v=1&epoch=${epoch}", header=browser)
    ws("ws_recv", "ok")
    ws("ws_send", "ok", binary=binary([0, 0, 1, 0]))
    ws("ws_recv", "ok")
    ws("ws_recv", "ok")
    ws("ws_close", "ok")
    # Rejections after the upgrade: a wrong protocol version or epoch closes with 4426 or 4409.
    ws("ws_open", "v2", path=socket + "?v=2&epoch=${epoch}", header=browser)
    ws("ws_recv", "v2")
    ws("ws_close", "v2")
    ws("ws_open", "epoch", path=socket + "?v=1&epoch=stale", header=browser)
    ws("ws_recv", "epoch")
    ws("ws_close", "epoch")
    # Rejections before it (each attempt answers with an HTTP status instead of 101).
    for n, (path, header) in enumerate([(socket + "?v=1", {"origin": ORIGIN}),
                                        (socket + "?v=1", OWNER),
                                        (socket + "?v=1", {**OWNER, "origin": "https://evil.example"}),
                                        (socket + "?v=1", {**OUTSIDER, "origin": ORIGIN}),
                                        (socket + "?v=1", {**GUEST, "origin": ORIGIN}),
                                        (PAGES + "/" + MISSING + "/collab?v=1", browser),
                                        (PAGES + "/nope/collab?v=1", browser),
                                        (socket + "?v=1&ticket=nope", {"origin": ORIGIN}),
                                        (socket + "?v=x", browser)]):
        ws("ws_open", "bad%d" % n, path=path, header=header)
    s.http("GET", socket + "?v=1", header=browser)
    return s


def main():
    directory = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))
    for scenario in [pages(), comments(), files(), export_errors(), collab_socket()]:
        scenario.write(directory)


if __name__ == "__main__":
    main()
