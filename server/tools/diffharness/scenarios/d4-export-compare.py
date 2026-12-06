#!/usr/bin/env python3
"""Compares the page export ZIPs of the Rust and the Go server (diffharness compares binary bodies byte by byte,
and two deflate encoders never give the same bytes).

It copies the d4-prep.sh SQLite base, has server A (Rust) write a page tree with files, links and every common block
there, then copies that result for A and B and downloads the same exports from both. It compares the response
headers (except Content-Length), the entry names and their order, the compression method of each entry and the
unpacked content, with the export time made equal.

    python3 d4-export-compare.py [--a-bin target/debug/orbit] [--b-bin /tmp/d4/orbit-go] [--base /tmp/d4/base.sqlite]
        [--vars /tmp/d4/vars] [--ports 24140,24141]

The ORBIT_* environment comes from the dev server on port 24011, as in diffharness; values are never printed.
Exit 0: same, 1: differences.
"""
import argparse
import io
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
import uuid
import zipfile

OWNED = {"ORBIT_DATABASE_PATH", "ORBIT_DATABASE_URL", "ORBIT_PUBLIC_ORIGIN", "ORBIT_ATTACHMENTS_PATH",
         "ORBIT_BACKUPS_PATH", "ORBIT_PORT", "ORBIT_BIND", "ORBIT_METRICS_LISTEN"}
ORIGIN = "http://127.0.0.1:8888"
PNG = bytes.fromhex("89504e470d0a1a0a0000000d4948445200000001000000010806000000"
                    "1f15c4890000000d49444154789c6360f8cfc0f01f0005000201e5274fb60000000049454e44ae426082")


def dev_env(port):
    out = subprocess.run(["ss", "-ltnpH", f"sport = :{port}"], capture_output=True, text=True).stdout
    match = re.search(r"pid=(\d+)", out)
    if not match:
        sys.exit(f"no dev server listens on {port}")
    with open(f"/proc/{match.group(1)}/environ", "rb") as f:
        entries = f.read().decode().split("\0")
    env = {"PATH": os.environ["PATH"], "HOME": os.environ["HOME"]}
    for entry in entries:
        name, _, value = entry.partition("=")
        if name.startswith("ORBIT_") and name not in OWNED and not name.startswith(("ORBIT_DEV_", "ORBIT_TEST_")):
            env[name] = value
    return env


class Server:
    def __init__(self, name, binary, folder, port, env):
        self.url = f"http://127.0.0.1:{port}"
        os.makedirs(os.path.join(folder, "attachments"), exist_ok=True)
        os.makedirs(os.path.join(folder, "backups"), exist_ok=True)
        self.log = open(os.path.join(folder, "server.log"), "w")
        self.proc = subprocess.Popen(
            [binary, "--database", os.path.join(folder, "orbit.sqlite"), "--attachments",
             os.path.join(folder, "attachments"), "--backups", os.path.join(folder, "backups"), "serve", "--listen",
             f"127.0.0.1:{port}", "--origin", ORIGIN],
            env={**env, "ORBIT_PUBLIC_ORIGIN": ORIGIN}, stdout=self.log, stderr=self.log)
        deadline = time.time() + 90
        while time.time() < deadline:
            try:
                urllib.request.urlopen(self.url + "/api/v1/health", timeout=2)
                return
            except urllib.error.HTTPError:
                return
            except OSError:
                if self.proc.poll() is not None:
                    sys.exit(f"{name} exited; log: {self.log.name}")
                time.sleep(0.3)
        sys.exit(f"{name} did not start; log: {self.log.name}")

    def stop(self):
        self.proc.terminate()
        self.proc.wait(30)
        self.log.close()

    def call(self, token, method, path, body=None, raw=None, content_type=None):
        data, headers = None, {"authorization": "Bearer " + token}
        if body is not None:
            data, headers["content-type"] = json.dumps(body).encode(), "application/json"
        if raw is not None:
            data, headers["content-type"] = raw, content_type
        request = urllib.request.Request(self.url + path, data=data, method=method, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                return response.status, {k.lower(): v for k, v in response.headers.items()}, response.read()
        except urllib.error.HTTPError as err:
            return err.code, {k.lower(): v for k, v in err.headers.items()}, err.read()


def text(value, **styles):
    return {"type": "text", "text": value, "styles": styles}


def block(kind, content=None, props=None, children=None, block_id=None):
    out = {"id": block_id or uuid.uuid4().hex[:12], "type": kind, "props": props or {}, "children": children or []}
    if content is not None:
        out["content"] = content
    return out


def build(server, ws, token):
    """Writes the tree on A and returns the exports to compare (path suffixes)."""
    pages = f"/api/v1/workspaces/{ws}/pages"

    def create(**body):
        status, _, payload = server.call(token, "POST", pages, body)
        assert status == 201, (status, payload)
        return json.loads(payload)["id"]

    def upload(page, name, content_type, data):
        boundary = "d4-export-boundary"
        raw = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\n"
               f"Content-Type: {content_type}\r\n\r\n").encode() + data + f"\r\n--{boundary}--\r\n".encode()
        status, _, payload = server.call(token, "POST", f"{pages}/{page}/files", raw=raw,
                                         content_type=f"multipart/form-data; boundary={boundary}")
        assert status in (200, 201), (status, payload)
        return json.loads(payload)["url"]

    def content(page, blocks):
        status, _, payload = server.call(token, "PATCH", f"{pages}/{page}", {"expected_version": 0, "content": blocks})
        assert status == 200, (status, payload)

    root = create(title="Export: Root / plan?", icon="🚀")
    child = create(title="Child", parent_id=root)
    twin = create(title="Child", parent_id=root)
    grand = create(title="Grand *child*", parent_id=child)
    create(title="", parent_id=grand)
    image = upload(root, "shot one.png", "image/png", PNG)
    notes = upload(root, "notes.txt", "text/plain", b"plain notes\n" * 50)
    same = upload(child, "shot one.png", "image/png", PNG)
    content(root, [
        block("heading", [text("Launch plan")], {"level": 1}),
        block("paragraph", [text("bold", bold=True), text(" and "), text("italic", italic=True), text(" "),
                            text("code", code=True), text(" "), text("strike", strike=True), text(" | pipe [x] *")]),
        block("paragraph", [{"type": "link", "href": "https://example.com/a b?q=1", "content": [text("site")]},
                            text(" "), {"type": "link", "href": f"{ORIGIN}/w/{ws}/pages/{child}",
                                        "content": [text("child link")]}]),
        block("bulletListItem", [text("one")], children=[block("bulletListItem", [text("nested")])]),
        block("numberedListItem", [text("first")]),
        block("numberedListItem", [text("second")]),
        block("checkListItem", [text("done")], {"checked": True}),
        block("checkListItem", [text("open")], {"checked": False}),
        block("codeBlock", [text("fn main() {\n    println!(\"```\");\n}")], {"language": "rust"}),
        block("quote", [text("quoted")]),
        block("image", None, {"url": image, "caption": "A shot", "name": "shot one.png"}),
        block("file", None, {"url": notes, "name": "notes.txt"}),
        block("page", [], {"pageId": child}),
        block("page", [], {"pageId": twin}),
        block("paragraph", [text("emoji 🎉 and unicode ü line")]),
        block("table", {"type": "tableContent", "rows": [{"cells": [[text("a")], [text("b|c")]]},
                                                          {"cells": [[text("1")], [text("2")]]}]}),
        block("paragraph", []),
    ])
    content(child, [block("image", None, {"url": same, "name": "shot one.png"}),
                    block("paragraph", [{"type": "link", "href": f"{ORIGIN}/w/{ws}/pages/{root}",
                                         "content": [text("back to root")]}])])
    content(grand, [block("paragraph", [text("deep")])])
    return [f"{pages}/{root}/export?format=markdown&children=true",
            f"{pages}/{root}/export?format=markdown",
            f"{pages}/{child}/export?format=markdown&children=true",
            f"{pages}/{grand}/export?format=markdown&children=false"]


EXPORTED_AT = re.compile(rb"exported_at: [^\n]*")


def unpack(body):
    archive = zipfile.ZipFile(io.BytesIO(body))
    entries = []
    for info in archive.infolist():
        data = EXPORTED_AT.sub(b"exported_at: <time>", archive.read(info))
        entries.append((info.filename, info.compress_type, info.external_attr >> 16, data))
    return entries


SHOW = False


def compare(name, a, b):
    problems = []
    status_a, headers_a, body_a = a
    status_b, headers_b, body_b = b
    if status_a != status_b:
        return [f"status A={status_a} B={status_b}: {body_b[:300]!r}"]
    for header in ("content-type", "content-disposition", "cache-control", "x-content-type-options"):
        if headers_a.get(header) != headers_b.get(header):
            problems.append(f"header {header}: A={headers_a.get(header)!r} B={headers_b.get(header)!r}")
    if status_a != 200:
        if body_a != body_b:
            problems.append(f"body A={body_a[:300]!r} B={body_b[:300]!r}")
        return problems
    entries_a, entries_b = unpack(body_a), unpack(body_b)
    names_a, names_b = [e[0] for e in entries_a], [e[0] for e in entries_b]
    if names_a != names_b:
        problems.append(f"entries A={names_a} B={names_b}")
    for ea, eb in zip(entries_a, entries_b):
        if ea[0] != eb[0]:
            continue
        if ea[1:3] != eb[1:3]:
            problems.append(f"{ea[0]}: method/mode A={ea[1:3]} B={eb[1:3]}")
        if ea[3] != eb[3]:
            problems.append(f"{ea[0]}: content differs\n--- A\n{ea[3][:2000].decode(errors='replace')}\n"
                            f"--- B\n{eb[3][:2000].decode(errors='replace')}")
    print(f"   {name}: {len(entries_a)} entries, A {len(body_a)} bytes, B {len(body_b)} bytes")
    for entry in entries_a if SHOW else []:
        print(f"   --- {entry[0]} (method {entry[1]}, mode {entry[2]:o})\n{entry[3][:3000].decode(errors='replace')}")
    return problems


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--a-bin", default="target/debug/orbit")
    parser.add_argument("--b-bin", default="/tmp/d4/orbit-go")
    parser.add_argument("--base", default="/tmp/d4/base.sqlite")
    parser.add_argument("--vars", default="/tmp/d4/vars")
    parser.add_argument("--ports", default="24140,24141")
    parser.add_argument("--env-port", type=int, default=24011)
    parser.add_argument("--keep", action="store_true")
    parser.add_argument("--show", action="store_true", help="print A's entries")
    args = parser.parse_args()
    global SHOW
    SHOW = args.show
    variables = dict(re.findall(r"--var (\w+)=(\S+)", open(args.vars).read()))
    ws, token = variables["ws"], variables["tok_owner"]
    port_a, port_b = (int(p) for p in args.ports.split(","))
    env = dev_env(args.env_port)
    work = tempfile.mkdtemp(prefix="d4-export-")
    seed = os.path.join(work, "seed")
    os.makedirs(seed)
    subprocess.run(["sqlite3", "-readonly", args.base, f".backup '{seed}/orbit.sqlite'"], check=True)
    writer = Server("seed (A)", args.a_bin, seed, port_a, env)
    try:
        exports = build(writer, ws, token)
    finally:
        writer.stop()
    sides = {}
    for side in ("a", "b"):
        folder = os.path.join(work, side)
        shutil.copytree(seed, folder, ignore=shutil.ignore_patterns("server.log"))
    server_a = Server("A", args.a_bin, os.path.join(work, "a"), port_a, env)
    server_b = Server("B", args.b_bin, os.path.join(work, "b"), port_b, env)
    problems = 0
    try:
        for path in exports:
            name = path.rsplit("/", 2)[-2][-6:] + "?" + path.split("?")[1]
            found = compare(name, server_a.call(token, "GET", path), server_b.call(token, "GET", path))
            for problem in found:
                print(f"== {name}: {problem}")
            problems += len(found)
    finally:
        server_a.stop()
        server_b.stop()
    if args.keep:
        print(f"work folder: {work}")
    else:
        shutil.rmtree(work)
    print(f"== summary: {len(exports)} exports compared, {problems} differences")
    sys.exit(1 if problems else 0)


main()
