#!/usr/bin/env python3
"""W5b parity of the Obsidian import, the Orbit import and the workspace exports, Rust (A) vs Go (B).

Both servers start from copies of one base (d2b-prep.sh: users owner, member, admin, guest, outsider with known
session tokens; the outsider owns the workspace "Foreign"). The same calls run on each side, and the script waits
for the background jobs by polling. It compares every status, the headers that matter, JSON bodies (ids, times
and request ids of the run masked), the pages the imports made (list and each page), the entries of the export
ZIPs (names, order, method, mode, bytes) and, last, the database rows with `diffh dbdiff`.

Phases (a Rust "seed" server first makes the export ZIP that both sides import, so both read the same bytes):
  obsidian  auth, roles, bad archives, scan, tree, start validation, import, cancel, state conflicts
  export    errors, a full export of the workspace with the imported pages, download, expiry, failed exports
  orbit     auth, roles, bad archives and manifests, the Rust export ZIPs imported into Foreign and into the
            same workspace, selection validation, cancel, state conflicts, URL validation

    w5-w5b-e2e.py --base /tmp/d2b/base-any.sqlite --go /tmp/w5/orbit-go-w5b [--only obsidian,export,orbit]
    w5-w5b-e2e.py --pg-template go_w5b_tpl --go /tmp/w5/orbit-go-w5b          # Postgres: go_w5b_e2e_a/_b/_seed
"""
import argparse
import datetime
import io
import json
import os
import re
import shutil
import signal
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.request
import zipfile

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], cwd=HERE, text=True).strip()
ORIGIN = "http://127.0.0.1:8888"
PG = "postgres://orbit:orbit@127.0.0.1:15432"
PORTS = {"seed": 25102, "a": 25100, "b": 25101}
TOKENS = {
    "owner": "d2b-owner-session-token-000000000000000000000000000000000000000",
    "member": "d2b-member-session-token-00000000000000000000000000000000000000",
    "admin": "d2b-admin-session-token-000000000000000000000000000000000000000",
    "guest": "d2b-guest-session-token-000000000000000000000000000000000000000",
    "outsider": "d2b-outsider-session-token-0000000000000000000000000000000000",
}
FOREIGN = "01a23dc1-0000-7000-8000-0000002b0f00"
MISSING = "01a23dc1-0000-7000-8000-0000000000ff"
OWNED = {"ORBIT_DATABASE_PATH", "ORBIT_DATABASE_URL", "ORBIT_PUBLIC_ORIGIN", "ORBIT_ATTACHMENTS_PATH",
         "ORBIT_BACKUPS_PATH", "ORBIT_PORT", "ORBIT_BIND", "ORBIT_METRICS_LISTEN"}
PNG = bytes.fromhex("89504e470d0a1a0a0000000d4948445200000001000000010806000000"
                    "1f15c4890000000d49444154789c6360f8cfc0f01f0005000201e5274fb60000000049454e44ae426082")


def psql(sql, db="orbit"):
    return subprocess.check_output(["psql", f"{PG}/{db}", "-Atq", "-v", "ON_ERROR_STOP=1", "-c", sql], text=True)


_ENV = {}


def dev_env(port=24011):
    """The ORBIT_* variables of the dev server on port, read once (the dev server may restart during a run)."""
    cache = "/tmp/w5/w5b-env.json"  # kept private (mode 600): it holds the app key of the dev server
    if not _ENV:
        out = subprocess.check_output(["ss", "-ltnpH", f"sport = :{port}"], text=True)
        found = re.search(r"pid=(\d+)", out)
        if found:
            for entry in open(f"/proc/{found.group(1)}/environ", "rb").read().split(b"\0"):
                name, _, value = entry.decode().partition("=")
                if name.startswith("ORBIT_") and name not in OWNED and not name.startswith(("ORBIT_DEV_", "ORBIT_TEST_")):
                    _ENV[name] = value
            fd = os.open(cache, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
            with os.fdopen(fd, "w") as f:
                json.dump(_ENV, f)
        else:
            _ENV.update(json.load(open(cache)))
    env = {"PATH": os.environ["PATH"], "HOME": os.environ["HOME"], **_ENV}
    env["ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE"] = "100000"
    env["ORBIT_RATE_LIMIT_AUTHENTICATION_PER_MINUTE"] = "100000"
    env["ORBIT_UPDATE_CHECK"] = "false"
    return env


class Server:
    def __init__(self, name, binary, base, work, pg_template=None):
        self.name, self.port = name, PORTS[name]
        self.url = f"http://127.0.0.1:{self.port}"
        self.dir = os.path.join(work, name)
        os.makedirs(os.path.join(self.dir, "attachments"))
        os.makedirs(os.path.join(self.dir, "backups"))
        env = dev_env()
        if pg_template:
            self.pg = f"go_w5b_e2e_{name}"
            psql(f"DROP DATABASE IF EXISTS {self.pg} WITH (FORCE)")
            psql(f"CREATE DATABASE {self.pg} TEMPLATE {pg_template}")
            env["ORBIT_DATABASE_URL"] = f"{PG}/{self.pg}"
            self.store, database = "pg:" + self.pg, []
        else:
            self.pg = None
            self.db = os.path.join(self.dir, "orbit.sqlite")
            subprocess.check_call(["sqlite3", "-readonly", base, f".backup '{self.db}'"])
            self.store, database = self.db, ["--database", self.db]
        env["ORBIT_PUBLIC_ORIGIN"] = ORIGIN
        env["RUST_MIN_STACK"] = str(64 << 20)
        self.log = open(os.path.join(self.dir, "server.log"), "w")
        self.proc = subprocess.Popen(
            ["nice", binary, *database, "--attachments", os.path.join(self.dir, "attachments"), "--backups",
             os.path.join(self.dir, "backups"), "serve", "--listen", f"127.0.0.1:{self.port}", "--origin", ORIGIN],
            env=env, stdout=self.log, stderr=self.log, start_new_session=True)
        deadline = time.time() + 120
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise SystemExit(f"{name} exited; see {self.log.name}")
            try:
                urllib.request.urlopen(self.url + "/health/live", timeout=2)
                return
            except Exception:
                time.sleep(0.5)
        self.stop()
        raise SystemExit(f"{name} did not start; see {self.log.name}")

    def stop(self):
        if self.proc.poll() is None:
            os.killpg(self.proc.pid, signal.SIGTERM)
            try:
                self.proc.wait(30)
            except subprocess.TimeoutExpired:
                os.killpg(self.proc.pid, signal.SIGKILL)

    def sql(self, statement, params=()):
        if self.pg:
            for value in params:
                statement = statement.replace("?", "'" + str(value).replace("'", "''") + "'", 1)
            out = psql(statement, self.pg)
            return [tuple(line.split("|")) for line in out.splitlines() if line]
        with sqlite3.connect(self.db, timeout=30) as conn:
            rows = conn.execute(statement, params).fetchall()
            conn.commit()
            return [tuple("" if v is None else str(v) for v in row) for row in rows]

    def call(self, who, method, path, body=None, raw=None, content_type=None, multipart=None, extra=None):
        """Returns (status, headers, body bytes). who is a TOKENS key, None or a literal bearer value."""
        headers = {"origin": ORIGIN}
        if who:
            headers["authorization"] = "Bearer " + TOKENS.get(who, who)
        data = None
        if body is not None:
            data, headers["content-type"] = json.dumps(body).encode(), "application/json"
        if raw is not None:
            data = raw if isinstance(raw, bytes) else raw.encode()
            if content_type:
                headers["content-type"] = content_type
        if multipart is not None:
            field, filename, payload = multipart
            disposition = f'form-data; name="{field}"' + (f'; filename="{filename}"' if filename is not None else "")
            data = (b"--b0undary\r\nContent-Disposition: " + disposition.encode() +
                    b"\r\nContent-Type: application/zip\r\n\r\n" + payload + b"\r\n--b0undary--\r\n")
            headers["content-type"] = "multipart/form-data; boundary=b0undary"
        headers.update(extra or {})
        request = urllib.request.Request(self.url + path, data=data, method=method, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                return response.status, {k.lower(): v for k, v in response.headers.items()}, response.read()
        except urllib.error.HTTPError as err:
            return err.code, {k.lower(): v for k, v in err.headers.items()}, err.read()


# ---- inputs ----

def zip_bytes(files, method=zipfile.ZIP_DEFLATED):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", method) as archive:
        for name, content in files:
            info = zipfile.ZipInfo(name, date_time=(2026, 1, 1, 0, 0, 0))
            if name.endswith("/"):
                info.external_attr = 0o40755 << 16
            else:
                info.compress_type = method
            archive.writestr(info, content)
    return out.getvalue()


NOTE_WELCOME = """---
title: Welcome home
tags: [alpha, beta/nested]
aliases:
  - Hi
  - Start
created: 2026-01-02
draft: false
---
# Welcome

A paragraph with **bold**, *italic*, ~~strike~~, ==highlight== and `code`. #inline-tag

See [[Plan]], [[Plan|the plan]], [[Notes/Sub/Deep#Section]], [[Hi]], [[Same]] and [[Nonexistent note]].

![[pic.png]]
![[missing.png]]
![[Plan]]

- [ ] open task
- [x] done task
  - nested bullet

1. one
2. two

> [!note] A callout
> with text

> plain quote

| a | b |
|---|---|
| 1 | 2 |

```python
print("hi")
```

%%hidden comment%%

Footnote[^1].

[^1]: The note.

[external](https://example.com/a?b=c) and <https://example.org>.
"""

VAULT = [
    ("Vault/", b""),
    ("Vault/Welcome.md", NOTE_WELCOME),
    ("Vault/Notes/Plan.md", "---\ntitle: Plan\n---\n# Plan\nBack to [[Welcome]] and [[Same]].\n"),
    ("Vault/Notes/Sub/Deep.md", "# Deep\n\n## Section\n\ntext with ![[doc.pdf]]\n"),
    ("Vault/Notes/Sub/Empty.md", ""),
    ("Vault/A/Same.md", "Same in A\n"),
    ("Vault/B/Same.md", "Same in B\n"),
    ("Vault/Caf\u00e9 \u2615.md", "# Caf\u00e9\n[[Welcome]]\n"),
    ("Vault/Archive/", b""),
    ("Vault/attachments/pic.png", PNG),
    ("Vault/attachments/doc.pdf", b"%PDF-1.4 fake\n"),
    ("Vault/attachments/unused.png", PNG),
    ("Vault/.obsidian/app.json", "{}"),
    ("Vault/.trash/old.md", "trashed\n"),
    ("Vault/drawing.canvas", "{}"),
]
EMPTY_VAULT = [("Vault/.obsidian/app.json", "{}"), ("Vault/pic.png", PNG)]
SLIP_VAULT = [("../evil.md", "# evil\n"), ("Vault/ok.md", "# ok\n")]
ABSOLUTE_VAULT = [("/abs.md", "# abs\n"), ("Vault/ok.md", "# ok\n")]
def special_zip(kind, base_files):
    """A zip with one hostile entry added to base_files: symlink, encrypted flag, bomb, backslash, NFD name."""
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as archive:
        for name, content in base_files:
            info = zipfile.ZipInfo(name, date_time=(2026, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            archive.writestr(info, content)
        info = zipfile.ZipInfo({"backslash": "Vault\\back.md", "nfd": "Vault/Cafe\u0301 nfd.md"}.get(kind, "Vault/x.md"),
                               date_time=(2026, 1, 1, 0, 0, 0))
        info.compress_type = zipfile.ZIP_DEFLATED
        data = "# x\n"
        if kind == "symlink":
            info.create_system, info.external_attr, data = 3, 0o120777 << 16, "Vault/ok.md"
        elif kind == "encrypted":
            info.flag_bits |= 0x1
        elif kind == "bomb":
            data = "0" * (60 * 1000 * 1000)
        archive.writestr(info, data)
    return out.getvalue()


def symlink_entry(name, target):
    info = zipfile.ZipInfo(name, date_time=(2026, 1, 1, 0, 0, 0))
    info.create_system = 3
    info.external_attr = (0o120777 << 16)
    return info, target


EDGE_VAULT = [
    ("Notes.md", "# Notes page\n[[Notes/Child]]\n"),
    ("Notes/Child.md", "---\ntags: not-a-list\ntitle: [unclosed\n---\nbody\n"),
    ("bad: name?*.md", "# weird name\n"),
    ("CASE/Mixed.md", "link [[mixed]] and [[MIXED]] and [[ mixed ]]\n"),
    ("deep/a/b/c/d/e/f/g/Leaf.md", "# leaf\n[[Leaf]] [[g/Leaf]] [[../x]]\n"),
    ("code.md", "```\n[[NotALink]]\n```\n`[[inline]]` ![[Notes#Heading]] [[Notes#^block]] ![[Notes.md]]\n"),
    ("big.md", "word " * 20000 + "\n"),
    ("crlf.md", "# crlf\r\n\r\ntext\r\n"),
    ("only-frontmatter.md", "---\ntitle: X\n---\n"),
    ("nul\x00.md", "x"),
    ("dup.md", "first"),
    ("dup.md", "second"),
    ("attachments/a b.png", PNG),
    ("embed.md", "![[a b.png]] ![](attachments/a%20b.png) ![alt](attachments/a b.png|200)\n"),
    ("data.csv", "a,b\n1,2\n"),
    ("README.txt", "not a note"),
]
FLAT_VAULT = [("one.md", "# One\n[[two]]\n"), ("two.md", "# Two\n")]


def vault_zip():
    return zip_bytes(VAULT)


def testdata_vault():
    root = os.path.join(ROOT, "server/internal/obsidian/testdata/vault")
    files = []
    for folder, _, names in sorted(os.walk(root)):
        for name in sorted(names):
            full = os.path.join(folder, name)
            files.append((os.path.relpath(full, root), open(full, "rb").read()))
    return zip_bytes(files)


def orbit_testdata(kind):
    return open(os.path.join(ROOT, f"server/internal/orbitimport/testdata/{kind}-export.zip"), "rb").read()


def orbit_files():
    source = zipfile.ZipFile(io.BytesIO(orbit_testdata("full")))
    return [(i.filename, source.read(i)) for i in source.infolist()]


def edited_export(manifest_patch=None, drop=(), extra=()):
    """The Rust full export with a changed manifest, files removed or files added."""
    source = zipfile.ZipFile(io.BytesIO(orbit_testdata("full")))
    files = []
    for info in source.infolist():
        if info.filename in drop:
            continue
        content = source.read(info)
        if info.filename == "manifest.json" and manifest_patch is not None:
            manifest = json.loads(content)
            manifest.update(manifest_patch)
            content = json.dumps(manifest)
        files.append((info.filename, content))
    return zip_bytes(files + list(extra))


# ---- masking and comparing ----

UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}")
RFC = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z")


class Masker:
    def __init__(self, start_ms, start_rfc):
        self.ids, self.start, self.rfc = {}, start_ms, start_rfc

    def id_new(self, value):
        try:
            return int(value.replace("-", "")[:12], 16) >= self.start
        except ValueError:
            return False

    def text(self, value):
        value = UUID.sub(lambda m: self.ids.setdefault(m.group(0), f"<id:{len(self.ids)}>")
                         if self.id_new(m.group(0)) else m.group(0), value)
        return RFC.sub(lambda m: "<time>" if m.group(0) >= self.rfc else m.group(0), value)

    def value(self, v):
        if isinstance(v, dict):
            return {k: ("<size>" if k == "size_bytes" and x is not None else self.value(x))
                    for k, x in v.items() if k != "request_id"}
        if isinstance(v, list):
            return [self.value(x) for x in v]
        if isinstance(v, str):
            return self.text(v)
        if isinstance(v, int) and not isinstance(v, bool) and self.start <= v < self.start + 86400000 * 400:
            return "<time>"
        return v


def diff(a, b, path=""):
    if type(a) is not type(b):
        return [f"{path or '/'}: A={json.dumps(a)[:200]} B={json.dumps(b)[:200]}"]
    if isinstance(a, dict):
        out = []
        for k in sorted(set(a) | set(b)):
            if k not in a:
                out.append(f"{path}/{k}: missing in A (B={json.dumps(b[k])[:200]})")
            elif k not in b:
                out.append(f"{path}/{k}: missing in B (A={json.dumps(a[k])[:200]})")
            else:
                out += diff(a[k], b[k], f"{path}/{k}")
        return out
    if isinstance(a, list):
        if len(a) != len(b):
            return [f"{path}: length A={len(a)} B={len(b)}: A={json.dumps(a)[:300]} B={json.dumps(b)[:300]}"]
        out = []
        for i, (x, y) in enumerate(zip(a, b)):
            out += diff(x, y, f"{path}/{i}")
        return out
    return [] if a == b else [f"{path or '/'}: A={json.dumps(a)[:200]} B={json.dumps(b)[:200]}"]


HEADERS = ("content-type", "content-disposition", "cache-control", "x-content-type-options")


class Flow:
    """The calls of one side. Each call is logged as (name, status, headers, parsed body or bytes)."""

    def __init__(self, server, ws):
        self.s, self.ws, self.log = server, ws, []
        self.base = f"/api/v1/workspaces/{ws}"

    def call(self, name, who, method, path, **kw):
        status, headers, raw = self.s.call(who, method, path, **kw)
        try:
            body = json.loads(raw) if raw else None
        except ValueError:
            body = raw
        logged = body
        if (name.startswith(("upload", "create")) or name.endswith(" upload")) and status == 201 and isinstance(body, dict):
            logged = {"id": body.get("id"), "racy": "the job may have run already"}
        if name.endswith("start") and status == 200 and isinstance(body, dict):
            logged = {"id": body.get("id"), "racy": "queued or already running"}
        self.log.append((name, status, headers, logged))
        if os.environ.get("W5B_TRACE"):
            print("  ", self.s.name, name, status, str(body)[:int(os.environ.get("W5B_TRACE_N","160"))] if not isinstance(body, bytes) else len(body))
        return status, body

    def wait(self, path, busy, who="owner", limit=240):
        deadline = time.time() + limit
        while time.time() < deadline:
            status, headers, raw = self.s.call(who, "GET", path)
            body = json.loads(raw) if raw else None
            if status != 200 or body.get("status") not in busy:
                return status, body
            time.sleep(0.4)
        return status, body

    def settle(self, name, path, busy, who="owner"):
        status, body = self.wait(path, busy, who)
        self.log.append((name, status, {}, body))
        if os.environ.get("W5B_TRACE"):
            print("  ", self.s.name, name, status, str(body)[:int(os.environ.get("W5B_TRACE_N", "160"))])
        return status, body


def known_pages(flow):
    """The pages of the workspace as the owner sees them: the list and each page's JSON."""
    flow.call("pages list", "owner", "GET", flow.base + "/pages")
    status, body = flow.log[-1][1], flow.log[-1][3]
    items = body.get("items", body.get("pages", [])) if isinstance(body, dict) else (body or [])
    for item in items:
        flow.call(f"page {item.get('title')!r}", "owner", "GET", f"{flow.base}/pages/{item['id']}")
    return items


# ---- phase: obsidian ----

def obsidian(flow, extra):
    ws, base = flow.ws, flow.base + "/imports/obsidian"
    call, settle = flow.call, flow.settle
    # Auth and roles.
    for who in (None, "owner", "member", "admin", "guest", "outsider"):
        call(f"list as {who}", who, "GET", base)
    call("outsider list in own workspace", "outsider", "GET", f"/api/v1/workspaces/{FOREIGN}/imports/obsidian")
    call("list bad workspace id", "owner", "GET", "/api/v1/workspaces/not-an-id/imports/obsidian")
    call("list unknown workspace", "owner", "GET", f"/api/v1/workspaces/{MISSING}/imports/obsidian")
    call("bad bearer", "d2b-nope", "GET", base)
    for who in (None, "guest", "outsider"):
        call(f"upload as {who}", who, "POST", base, multipart=("file", "v.zip", vault_zip()))
    call("get unknown", "owner", "GET", f"{base}/{MISSING}")
    call("get bad id", "owner", "GET", f"{base}/nope")
    call("get no session", None, "GET", f"{base}/{MISSING}")
    call("start unknown", "owner", "POST", f"{base}/{MISSING}/start",
         body={"selection": {"all": True}, "destination": {"private": True}})
    call("start bad id", "owner", "POST", f"{base}/nope/start", body={"selection": {"all": True}})
    call("cancel unknown", "owner", "POST", f"{base}/{MISSING}/cancel")
    call("cancel bad id", "owner", "POST", f"{base}/nope/cancel")
    call("cancel no session", None, "POST", f"{base}/{MISSING}/cancel")

    # Upload shapes that fail or settle as failed.
    call("upload json body", "owner", "POST", base, body={"file": "x"})
    call("upload no body", "owner", "POST", base)
    call("upload text/plain", "owner", "POST", base, raw="x", content_type="text/plain")
    call("upload other field", "owner", "POST", base, multipart=("other", "v.zip", vault_zip()))
    status, body = call("upload without filename", "owner", "POST", base, multipart=("file", None, FLAT_zip()))
    if status == 201:
        settle("no filename settled", f"{base}/{body['id']}", ("scanning",))
        call("no filename cancel", "owner", "POST", f"{base}/{body['id']}/cancel")
    for label, payload in (("not a zip", b"not a zip"), ("empty file", b""), ("truncated zip", vault_zip()[:600]),
                           ("no notes", zip_bytes(EMPTY_VAULT)), ("zip-slip", zip_bytes(SLIP_VAULT)),
                           ("absolute path", zip_bytes(ABSOLUTE_VAULT)), ("empty zip", zip_bytes([])),
                           ("symlink entry", special_zip("symlink", VAULT)),
                           ("encrypted entry", special_zip("encrypted", VAULT)),
                           ("zip bomb", special_zip("bomb", VAULT)),
                           ("backslash name", special_zip("backslash", VAULT)),
                           ("nfd name", special_zip("nfd", VAULT))):
        status, body = call(f"upload {label}", "owner", "POST", base, multipart=("file", "v.zip", payload))
        if status == 201:
            settle(f"{label} settled", f"{base}/{body['id']}", ("scanning",))
            started, _ = call(f"{label} start", "owner", "POST", f"{base}/{body['id']}/start",
                              body={"selection": {"all": True}, "destination": {"private": True}})
            if started == 200:  # a cancel would race with the job, so let it finish
                settle(f"{label} import done", f"{base}/{body['id']}", ("queued", "importing"))
            call(f"{label} cancel", "owner", "POST", f"{base}/{body['id']}/cancel")

    # The vault: scan, views, validation, then the real import.
    status, created = call("upload vault", "owner", "POST", base, multipart=("file", "My Vault.zip", vault_zip()))
    if status != 201:
        print("vault upload", status, created)
    vid = created["id"]
    settle("vault scanned", f"{base}/{vid}", ("scanning",))
    call("vault tree", "owner", "GET", f"{base}/{vid}?include=tree")
    call("vault unknown include", "owner", "GET", f"{base}/{vid}?include=nope")
    call("vault unknown query", "owner", "GET", f"{base}/{vid}?x=1")
    call("vault as member", "member", "GET", f"{base}/{vid}")
    call("vault as admin", "admin", "GET", f"{base}/{vid}")
    call("start as member", "member", "POST", f"{base}/{vid}/start",
         body={"selection": {"all": True}, "destination": {"private": True}})
    call("cancel as member", "member", "POST", f"{base}/{vid}/cancel")
    sel_all, private = {"all": True}, {"private": True}
    start = lambda sel, dest=private: {"selection": sel, "destination": dest}
    bad = [
        ("no body", None), ("empty object", {}), ("all false", start({"all": False})),
        ("all and paths", start({"all": True, "paths": ["Welcome.md"]})),
        ("empty paths", start({"paths": []})), ("paths null", start({"paths": None})),
        ("unknown path", start({"paths": ["nope.md"]})),
        ("path of a non-note", start({"paths": ["attachments/pic.png"]})),
        ("path wrong type", start({"paths": [1]})), ("unknown selection field", start({"all": True, "x": 1})),
        ("unknown teamspace", start(sel_all, {"teamspace_id": MISSING})),
        ("malformed teamspace", start(sel_all, {"teamspace_id": "x"})),
        ("unknown parent", start(sel_all, {"parent_page_id": MISSING})),
        ("malformed parent", start(sel_all, {"parent_page_id": "x"})),
        ("private and teamspace", start(sel_all, {"private": True, "teamspace_id": MISSING})),
        ("other teamspace wrong workspace", start(sel_all, {"teamspace_id": FOREIGN})),
    ]
    for label, body in bad:
        if body is None:
            call(f"start {label}", "owner", "POST", f"{base}/{vid}/start")
        else:
            call(f"start {label}", "owner", "POST", f"{base}/{vid}/start", body=body)
    call("start broken json", "owner", "POST", f"{base}/{vid}/start", raw="{", content_type="application/json")
    call("start as outsider", "outsider", "POST", f"{base}/{vid}/start", body=start(sel_all))
    call("after bad starts", "owner", "GET", f"{base}/{vid}")
    call("vault start", "owner", "POST", f"{base}/{vid}/start",
         body={"selection": {"paths": ["Welcome.md", "Notes", "A", "A/Same.md"]}})
    # A second start while the import runs or after it completed.
    call("start again", "owner", "POST", f"{base}/{vid}/start", body=start(sel_all))
    status, racing = call("upload during import", "owner", "POST", base, multipart=("file", "v.zip", vault_zip()))
    if status == 201:  # the import finished first: the answer depends on timing, so keep the state the same
        settle("racing scanned", f"{base}/{racing['id']}", ("scanning",))
        call("racing cancel", "owner", "POST", f"{base}/{racing['id']}/cancel")
    settle("vault done", f"{base}/{vid}", ("queued", "importing"))
    call("cancel completed", "owner", "POST", f"{base}/{vid}/cancel")
    call("start completed", "owner", "POST", f"{base}/{vid}/start", body=start(sel_all))
    # A second vault, cancelled once it is scanned.
    status, second = call("upload second", "owner", "POST", base, multipart=("file", "second.zip", vault_zip()))
    settle("second scanned", f"{base}/{second['id']}", ("scanning",))
    call("cancel second", "owner", "POST", f"{base}/{second['id']}/cancel")
    call("cancel second again", "owner", "POST", f"{base}/{second['id']}/cancel")
    call("start the cancelled", "owner", "POST", f"{base}/{second['id']}/start", body=start(sel_all))
    call("get the cancelled", "owner", "GET", f"{base}/{second['id']}")
    # A new upload replaces a ready import: the old one is cancelled.
    status, third = call("upload third", "owner", "POST", base, multipart=("file", "third.zip", zip_bytes(FLAT_VAULT)))
    settle("third scanned", f"{base}/{third['id']}", ("scanning",))
    status, fourth = call("upload fourth over a ready one", "owner", "POST", base,
                          multipart=("file", "fourth.zip", zip_bytes(FLAT_VAULT)))
    if status == 201:
        settle("fourth scanned", f"{base}/{fourth['id']}", ("scanning",))
        call("get the third after the fourth", "owner", "GET", f"{base}/{third['id']}")
        call("cancel the fourth", "owner", "POST", f"{base}/{fourth['id']}/cancel")
    call("list after", "owner", "GET", base)
    call("list as member after", "member", "GET", base)
    known_pages(flow)
    # A second import of the full vault into a parent page and into a teamspace, then flat vault, then testdata.
    pages = flow.log[-1]
    status, listing = call("pages for parent", "owner", "GET", flow.base + "/pages")
    first = next(iter(listing.get("items", listing.get("pages", [])) if isinstance(listing, dict) else listing), None)
    for label, payload, dest in (
        ("full under parent", vault_zip(), {"parent_page_id": first and first["id"]}),
        ("flat vault private", zip_bytes(FLAT_VAULT), private),
        ("testdata vault", testdata_vault(), private),
        ("default destination", zip_bytes(FLAT_VAULT), {}),
    ):
        status, body = call(f"upload {label}", "owner", "POST", base, multipart=("file", "x.zip", payload))
        if status != 201:
            continue
        iid = body["id"]
        settle(f"{label} scanned", f"{base}/{iid}", ("scanning",))
        call(f"{label} start", "owner", "POST", f"{base}/{iid}/start", body=start(sel_all, dest))
        settle(f"{label} done", f"{base}/{iid}", ("queued", "importing"))
    # Edge vault into the first teamspace, selected by paths.
    status, teamspaces = call("teamspaces", "owner", "GET", flow.base + "/teamspaces")
    spaces = teamspaces.get("items", teamspaces) if isinstance(teamspaces, dict) else teamspaces
    space = spaces[0]["id"] if spaces else MISSING
    status, body = call("upload edge vault", "owner", "POST", base, multipart=("file", "edge.zip", zip_bytes(EDGE_VAULT)))
    if status == 201:
        iid = body["id"]
        settle("edge scanned", f"{base}/{iid}", ("scanning",))
        call("edge tree", "owner", "GET", f"{base}/{iid}?include=tree")
        call("edge start in teamspace", "owner", "POST", f"{base}/{iid}/start",
             body=start(sel_all, {"teamspace_id": space}))
        settle("edge done", f"{base}/{iid}", ("queued", "importing"))
    status, body = call("upload paths vault", "owner", "POST", base, multipart=("file", "p.zip", vault_zip()))
    if status == 201:
        iid = body["id"]
        settle("paths scanned", f"{base}/{iid}", ("scanning",))
        call("paths start in teamspace", "owner", "POST", f"{base}/{iid}/start",
             body=start({"paths": ["Notes/Sub/Deep.md", "B"]}, {"teamspace_id": space}))
        settle("paths done", f"{base}/{iid}", ("queued", "importing"))
    # Member import into a private space; member lists only their own.
    status, body = call("member upload", "member", "POST", base, multipart=("file", "m.zip", zip_bytes(FLAT_VAULT)))
    if status == 201:
        settle("member scanned", f"{base}/{body['id']}", ("scanning",), "member")
        call("member start", "member", "POST", f"{base}/{body['id']}/start", body=start(sel_all), )
        settle("member done", f"{base}/{body['id']}", ("queued", "importing"), "member")
        call("owner reads the member's", "owner", "GET", f"{base}/{body['id']}")
    known_pages(flow)
    extra["obsidian_done"] = True


def FLAT_zip():
    return zip_bytes(FLAT_VAULT)


# ---- phase: export ----

def export(flow, extra):
    base = flow.base + "/exports"
    ws = flow.ws
    call = flow.call
    for who in (None, "member", "guest", "outsider"):
        call(f"create as {who}", who, "POST", base)
        call(f"list as {who}", who, "GET", base)
    call("bad workspace id", "owner", "GET", "/api/v1/workspaces/not-an-id/exports")
    call("unknown workspace", "owner", "POST", f"/api/v1/workspaces/{MISSING}/exports")
    call("download no session", None, "GET", f"{base}/{MISSING}/download")
    call("download bad id", "owner", "GET", f"{base}/nope/download")
    call("download unknown", "owner", "GET", f"{base}/{MISSING}/download")
    call("download as member", "member", "GET", f"{base}/{MISSING}/download")
    call("foreign owner creates in the workspace", "outsider", "POST", base)
    call("empty list", "owner", "GET", base)
    status, created = call("create", "owner", "POST", base)
    eid = created["id"]
    call("create again", "owner", "POST", base)
    call("download before ready", "owner", "GET", f"{base}/{eid}/download")
    deadline = time.time() + 240
    state = None
    while time.time() < deadline:
        rows = flow.s.sql("SELECT status FROM workspace_exports WHERE id = ?", (eid,))
        state = rows and rows[0][0]
        if state in ("ready", "failed"):
            break
        time.sleep(0.3)
    flow.log.append(("export job", 0, {}, state))
    call("list", "owner", "GET", base)
    call("list admin", "admin", "GET", base)
    call("download as member", "member", "GET", f"{base}/{eid}/download")
    call("download as guest", "guest", "GET", f"{base}/{eid}/download")
    call("download as outsider", "outsider", "GET", f"{base}/{eid}/download")
    call("download via foreign workspace", "outsider", "GET", f"/api/v1/workspaces/{FOREIGN}/exports/{eid}/download")
    call("download as admin", "admin", "GET", f"{base}/{eid}/download")
    call("download head", "owner", "HEAD", f"{base}/{eid}/download")
    call("download range", "owner", "GET", f"{base}/{eid}/download", extra={"range": "bytes=0-99"})
    status, headers, raw = flow.s.call("owner", "GET", f"{base}/{eid}/download")
    flow.log.append(("download", status, headers, raw))
    extra["export_zip"] = raw
    # The admin's export, the owner downloads it.
    status, other = call("admin create", "admin", "POST", base)
    if status in (200, 201, 202):
        while True:
            rows = flow.s.sql("SELECT status FROM workspace_exports WHERE id = ?", (other["id"],))
            if rows and rows[0][0] in ("ready", "failed"):
                break
            time.sleep(0.3)
        call("owner downloads the admin's", "owner", "GET", f"{base}/{other['id']}/download")
    # Expired and failed exports, and a file removed from disk.
    now = int(time.time() * 1000)
    flow.s.sql("UPDATE workspace_exports SET expires_at = ? WHERE id = ?", (now - 1000, eid))
    call("download expired", "owner", "GET", f"{base}/{eid}/download")
    call("list with an expired", "owner", "GET", base)
    flow.s.sql("UPDATE workspace_exports SET expires_at = ? WHERE id = ?", (now + 86400000, eid))
    saved = flow.s.sql("SELECT location, size_bytes, completed_at FROM workspace_exports WHERE id = ?", (eid,))[0]
    flow.s.sql("UPDATE workspace_exports SET status = 'failed', location = NULL, size_bytes = NULL, "
               "completed_at = NULL WHERE id = ?", (eid,))
    call("download failed", "owner", "GET", f"{base}/{eid}/download")
    call("list with a failed", "owner", "GET", base)
    flow.s.sql("UPDATE workspace_exports SET status = 'ready', location = ?, size_bytes = ?, completed_at = ? "
               "WHERE id = ?", (*saved, eid))
    path = os.path.join(flow.s.dir, "backups", "exports", ws, eid + ".zip")
    if os.path.exists(path):
        os.rename(path, path + ".gone")
        call("download file missing", "owner", "GET", f"{base}/{eid}/download")
        os.rename(path + ".gone", path)
    # Rows count and the audit trail.
    rows = flow.s.sql("SELECT mode, status, location, CASE WHEN size_bytes > 0 THEN 1 ELSE 0 END, "
                      "CASE WHEN completed_at IS NULL THEN 0 ELSE 1 END FROM workspace_exports "
                      "ORDER BY created_at, mode")
    flow.log.append(("workspace_exports rows", 0, {}, rows))
    audit = flow.s.sql("SELECT action, resource_type, metadata_json FROM audit_events "
                       "WHERE action LIKE 'workspace.export%' ORDER BY action, resource_type, metadata_json")
    flow.log.append(("export audit rows", 0, {}, audit))


# ---- phase: orbit ----

def orbit(flow, extra):
    ws = flow.ws
    base = flow.base + "/imports/orbit"
    call, settle = flow.call, flow.settle
    full, personal = orbit_testdata("full"), orbit_testdata("personal")
    rust_export = extra.get("seed_export")
    upload = lambda name, who, payload, path=base + "/upload", w=None: call(
        name, who, "POST", path, multipart=("file", "export.zip", payload))
    for who in (None, "owner", "member", "admin", "guest", "outsider"):
        call(f"list as {who}", who, "GET", base)
    call("list bad workspace id", "owner", "GET", "/api/v1/workspaces/nope/imports/orbit")
    call("list unknown workspace", "owner", "GET", f"/api/v1/workspaces/{MISSING}/imports/orbit")
    for who in (None, "guest", "outsider"):
        upload(f"upload as {who}", who, full)
    call("get unknown", "owner", "GET", f"{base}/{MISSING}")
    call("get bad id", "owner", "GET", f"{base}/nope")
    call("get no session", None, "GET", f"{base}/{MISSING}")
    call("start unknown", "owner", "POST", f"{base}/{MISSING}/start", body={"selection": {}})
    call("start bad id", "owner", "POST", f"{base}/nope/start", body={"selection": {}})
    call("cancel unknown", "owner", "POST", f"{base}/{MISSING}/cancel")
    call("cancel bad id", "owner", "POST", f"{base}/nope/cancel")
    call("cancel no session", None, "POST", f"{base}/{MISSING}/cancel")
    # URL imports: the fetch fails or is refused before any network call that works.
    for label, body in (
        ("empty", {"url": "", "token": ""}), ("ftp", {"url": "ftp://x", "token": "t"}),
        ("no scheme", {"url": "orbit.example.com", "token": "t"}),
        ("no token", {"url": "https://orbit.example.com", "token": ""}),
        ("loopback", {"url": "http://127.0.0.1:1", "token": "orbit_pat_x"}),
        ("localhost https", {"url": "https://localhost:1", "token": "orbit_pat_x"}),
        ("private address", {"url": "https://10.0.0.1", "token": "orbit_pat_x"}),
        ("credentials in url", {"url": "https://u:p@example.com", "token": "orbit_pat_x"}),
        ("wrong types", {"url": 1, "token": 2}), ("unknown field", {"url": "https://x.test", "token": "t", "z": 1}),
        ("missing url", {"token": "t"}),
        ("token with space", {"url": "https://orbit.example.com", "token": "has space"}),
    ):
        status, body_ = call(f"create url {label}", "owner", "POST", base, body=body)
        if status == 201:
            settle(f"create url {label} settled", f"{base}/{body_['id']}", ("fetching", "reading", "scanning"))
            call(f"create url {label} cancel", "owner", "POST", f"{base}/{body_['id']}/cancel")
    call("create no body", "owner", "POST", base)
    call("create broken json", "owner", "POST", base, raw="{", content_type="application/json")
    call("create as guest", "guest", "POST", base, body={"url": "https://orbit.example.com", "token": "t"})
    call("create no session", None, "POST", base, body={"url": "https://orbit.example.com", "token": "t"})
    # Upload shapes.
    call("upload json body", "owner", "POST", base + "/upload", body={"file": "x"})
    call("upload no body", "owner", "POST", base + "/upload")
    call("upload text/plain", "owner", "POST", base + "/upload", raw="x", content_type="text/plain")
    call("upload other field", "owner", "POST", base + "/upload", multipart=("other", "e.zip", full))
    status, body = call("upload no filename", "owner", "POST", base + "/upload", multipart=("file", None, full))
    if status == 201:
        settle("no filename settled", f"{base}/{body['id']}", ("fetching", "reading", "scanning"))
        call("no filename cancel", "owner", "POST", f"{base}/{body['id']}/cancel")
    broken = [
        ("not a zip", b"not a zip"), ("empty file", b""), ("truncated", full[:1500]), ("empty zip", zip_bytes([])),
        ("no manifest", edited_export(drop=("manifest.json",))),
        ("no workspace.json", edited_export(drop=("workspace.json",))),
        ("manifest not json", zip_bytes([("manifest.json", "{")])),
        ("wrong format", edited_export({"format": "other"})), ("wrong version", edited_export({"version": 2})),
        ("wrong mode", edited_export({"mode": "weird"})), ("no mode", edited_export({"mode": None})),
        ("zip-slip entry", edited_export(extra=[("../evil.txt", "x")])),
        ("backslash entry", edited_export(extra=[("pages\\x.md", "x")])),
        ("symlink entry", special_zip("symlink", orbit_files())),
        ("encrypted entry", special_zip("encrypted", orbit_files())),
        ("zip bomb", special_zip("bomb", orbit_files())),
        ("stored not deflated", zip_bytes([(i.filename, zipfile.ZipFile(io.BytesIO(full)).read(i))
                                           for i in zipfile.ZipFile(io.BytesIO(full)).infolist()],
                                          zipfile.ZIP_STORED)),
    ]
    for label, payload in broken:
        status, body = upload(f"upload {label}", "owner", payload)
        if status == 201:
            settle(f"{label} settled", f"{base}/{body['id']}", ("fetching", "reading", "scanning"))
            call(f"{label} tree", "owner", "GET", f"{base}/{body['id']}?include=tree")
            started, _ = call(f"{label} start", "owner", "POST", f"{base}/{body['id']}/start", body={"selection": {}})
            if started == 200:
                settle(f"{label} import done", f"{base}/{body['id']}", ("queued", "importing"))
            call(f"{label} cancel", "owner", "POST", f"{base}/{body['id']}/cancel")
    # Role rules: a member may import only a personal export.
    status, body = upload("member uploads a full export", "member", full)
    if status == 201:
        settle("member full settled", f"{base}/{body['id']}", ("fetching", "reading", "scanning"), "member")
        call("member full cancel", "member", "POST", f"{base}/{body['id']}/cancel")
    status, body = upload("admin uploads a full export", "admin", full)
    if status == 201:
        settle("admin full settled", f"{base}/{body['id']}", ("fetching", "reading", "scanning"), "admin")
        call("admin full cancel", "admin", "POST", f"{base}/{body['id']}/cancel")

    def run(label, payload, who, selection, path=base, target_ws=None):
        """Upload, read, view the tree, start with the selection (or a callable), wait."""
        status, created = call(f"{label} upload", who, "POST", path + "/upload", multipart=("file", "x.zip", payload))
        if status != 201:
            return None
        iid = created["id"]
        settle(f"{label} read", f"{path}/{iid}", ("fetching", "reading", "scanning"), who)
        status, tree = call(f"{label} tree", who, "GET", f"{path}/{iid}?include=tree")
        call(f"{label} plain", who, "GET", f"{path}/{iid}")
        call(f"{label} unknown include", who, "GET", f"{path}/{iid}?include=x")
        call(f"{label} list", who, "GET", path)
        call(f"{label} owner sees someone else's", "owner" if who != "owner" else "member", "GET", f"{path}/{iid}")
        tree = (tree or {}).get("tree") or {}
        sel = selection(tree) if callable(selection) else selection
        return iid, tree, sel

    def everything(tree):
        return {"project_ids": [p["id"] for p in tree.get("projects", [])],
                "teamspace_ids": [t["id"] for t in tree.get("teamspaces", [])],
                "include_private_pages": True, "include_custom_pages": True,
                "channel_ids": [c["id"] for c in tree.get("channels", [])]}

    def finish(label, who, path, iid, sel, validations=()):
        for name, body in validations:
            if body is None:
                call(f"{label} start {name}", who, "POST", f"{path}/{iid}/start")
            else:
                call(f"{label} start {name}", who, "POST", f"{path}/{iid}/start", body=body)
        call(f"{label} start", who, "POST", f"{path}/{iid}/start", body={"selection": sel})
        call(f"{label} start again", who, "POST", f"{path}/{iid}/start", body={"selection": sel})
        settle(f"{label} done", f"{path}/{iid}", ("queued", "importing"), who)
        call(f"{label} start after done", who, "POST", f"{path}/{iid}/start", body={"selection": sel})
        call(f"{label} cancel after done", who, "POST", f"{path}/{iid}/cancel")

    validations = [
        ("no body", None), ("no selection", {}), ("selection null", {"selection": None}),
        ("unknown project", {"selection": {"project_ids": [MISSING]}}),
        ("unknown teamspace", {"selection": {"teamspace_ids": [MISSING]}}),
        ("unknown channel", {"selection": {"channel_ids": [MISSING]}}),
        ("malformed project", {"selection": {"project_ids": ["x"]}}),
        ("wrong types", {"selection": {"project_ids": "x"}}),
        ("unknown field", {"selection": {"zzz": 1}}),
    ]
    # Full export into the same workspace (owner), selection by parts.
    got = run("full same", full, "owner", everything)
    if got:
        iid, tree, sel = got
        call("full same cancel ready", "owner", "POST", f"{base}/{iid}/cancel")
        call("full same cancel again", "owner", "POST", f"{base}/{iid}/cancel")
        call("full same start after cancel", "owner", "POST", f"{base}/{iid}/start", body={"selection": sel})
    got = run("full same 2", full, "owner", everything)
    if got:
        iid, tree, sel = got
        call("start as member", "member", "POST", f"{base}/{iid}/start", body={"selection": sel})
        finish("full same 2", "owner", base, iid, sel, validations)
    got = run("full only projects", full, "owner",
              lambda t: {"project_ids": [p["id"] for p in t.get("projects", [])], "include_private_pages": False,
                         "include_custom_pages": False})
    if got:
        finish("full only projects", "owner", base, got[0], got[2])
    got = run("full nothing", full, "owner", {})
    if got:
        finish("full nothing", "owner", base, got[0], got[2])
    # Into another workspace (Foreign), by its owner.
    fbase = f"/api/v1/workspaces/{FOREIGN}/imports/orbit"
    got = run("foreign full", full, "outsider", everything, path=fbase)
    if got:
        finish("foreign full", "outsider", fbase, got[0], got[2], validations[:3])
    # Personal export by a member and by the owner.
    got = run("personal member", personal, "member",
              lambda t: {"include_private_pages": True, "channel_ids": [c["id"] for c in t.get("channels", [])]})
    if got:
        iid, tree, sel = got
        call("personal member with projects", "member", "POST", f"{base}/{iid}/start",
             body={"selection": {"project_ids": [MISSING], "include_custom_pages": True}})
        finish("personal member", "member", base, iid, sel)
    got = run("personal owner", personal, "owner",
              lambda t: {"include_private_pages": True, "channel_ids": [c["id"] for c in t.get("channels", [])]})
    if got:
        finish("personal owner", "owner", base, got[0], got[2])
    # The export Rust made of this very workspace (with the pages the Obsidian import created).
    if rust_export:
        got = run("rust export same", rust_export, "owner", everything)
        if got:
            finish("rust export same", "owner", base, got[0], got[2])
        got = run("rust export foreign", rust_export, "outsider", everything, path=fbase)
        if got:
            finish("rust export foreign", "outsider", fbase, got[0], got[2])
    call("final list", "owner", "GET", base)
    call("final list foreign", "outsider", "GET", fbase)
    known_pages(flow)
    flow.call("foreign pages", "outsider", "GET", f"/api/v1/workspaces/{FOREIGN}/pages")
    flow.call("projects after", "owner", "GET", flow.base + "/projects")
    flow.call("foreign projects after", "outsider", "GET", f"/api/v1/workspaces/{FOREIGN}/projects")


PHASES = {"obsidian": obsidian, "export": export, "orbit": orbit}


# ---- archives ----

TIME = re.compile(rb"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z")
UUID_B = re.compile(rb"[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}")


def mask_bytes(data, start_ms, start_rfc, ids):
    def when(match):
        return b"<time>" if match.group().decode() >= start_rfc else match.group()

    def ident(match):
        value = match.group().decode()
        if int(value.replace("-", "")[:12], 16) >= start_ms:
            return ids.setdefault(value, f"<id:{len(ids)}>").encode()
        return match.group()
    return UUID_B.sub(ident, TIME.sub(when, data))


def unpack(data, start_ms, start_rfc):
    archive, ids = zipfile.ZipFile(io.BytesIO(data)), {}
    out = []
    for info in archive.infolist():
        content = archive.read(info)
        masked = mask_bytes(content, start_ms, start_rfc, ids)
        out.append((info.filename, info.compress_type, info.external_attr >> 16, masked))
    return out


def compare_archives(name, a, b, start_ms, start_rfc):
    problems = []
    ea, eb = unpack(a, start_ms, start_rfc), unpack(b, start_ms, start_rfc)
    na, nb = [e[0] for e in ea], [e[0] for e in eb]
    if na != nb:
        problems.append(f"{name}: entries A={na} B={nb}")
    for x, y in zip(ea, eb):
        if x[0] != y[0]:
            continue
        if x[1:3] != y[1:3]:
            problems.append(f"{name} {x[0]}: method/mode A={x[1:3]} B={y[1:3]}")
        if x[3] != y[3]:
            problems.append(f"{name} {x[0]}: content differs ({len(x[3])} vs {len(y[3])} bytes)\n--- A\n"
                            f"{x[3][:600].decode(errors='replace')}\n--- B\n{y[3][:600].decode(errors='replace')}")
    print(f"   {name}: {len(ea)} entries, A {len(a)} bytes, B {len(b)} bytes")
    return problems


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--base")
    parser.add_argument("--pg-template")
    parser.add_argument("--go", required=True)
    parser.add_argument("--rust", default=os.path.join(ROOT, "target/debug/orbit"))
    parser.add_argument("--only", default="obsidian,export,orbit")
    parser.add_argument("--keep", action="store_true")
    args = parser.parse_args()
    phases = args.only.split(",")
    query = "SELECT id FROM workspaces ORDER BY created_at LIMIT 1"
    if args.pg_template:
        ws = subprocess.check_output(["psql", f"{PG}/{args.pg_template}", "-Atc", query], text=True).strip()
    else:
        ws = subprocess.check_output(["sqlite3", args.base, query], text=True).strip()
    work = "/tmp/w5/w5b-work"
    shutil.rmtree(work, ignore_errors=True)
    os.makedirs(work)
    extra = {}
    stores = []

    def run_side(name, binary):
        server = Server(name, binary, args.base, work, args.pg_template)
        stores.append(server.store)
        flow = Flow(server, ws)
        side_extra = dict(extra)
        try:
            for phase in phases:
                PHASES[phase](flow, side_extra)
            time.sleep(1)
        finally:
            server.stop()
        return flow, side_extra

    start = datetime.datetime.now(datetime.timezone.utc)
    start_ms, start_rfc = int(start.timestamp() * 1000), start.strftime("%Y-%m-%dT%H:%M:%S")
    # The seed: Rust imports the vault, then exports the workspace. Both sides import that ZIP in the orbit phase.
    if "orbit" in phases:
        seed_phases = [p for p in phases if p in ("obsidian", "export")] or ["export"]
        server = Server("seed", args.rust, args.base, work, args.pg_template)
        try:
            seed = Flow(server, ws)
            seed_extra = {}
            for phase in seed_phases:
                PHASES[phase](seed, seed_extra)
            if "export_zip" not in seed_extra:
                export(seed, seed_extra)
            extra["seed_export"] = seed_extra["export_zip"]
        finally:
            server.stop()
        if args.pg_template:
            psql(f"DROP DATABASE IF EXISTS {server.pg} WITH (FORCE)")
        shutil.rmtree(os.path.join(work, "seed"))
        start = datetime.datetime.now(datetime.timezone.utc)
        start_ms, start_rfc = int(start.timestamp() * 1000), start.strftime("%Y-%m-%dT%H:%M:%S")
        stores.clear()
    flow_a, extra_a = run_side("a", args.rust)
    flow_b, extra_b = run_side("b", args.go)
    differing = 0
    ma, mb = Masker(start_ms, start_rfc), Masker(start_ms, start_rfc)
    if len(flow_a.log) != len(flow_b.log):
        print(f"== log length A={len(flow_a.log)} B={len(flow_b.log)}")
    for (name, sa, ha, ba), (_, sb, hb, bb) in zip(flow_a.log, flow_b.log):
        lines = [f"status: A={sa} B={sb}"] if sa != sb else []
        for header in HEADERS:
            if ha.get(header) != hb.get(header) and not (header == "content-disposition" and sa >= 300):
                lines.append(f"header {header}: A={ha.get(header)!r} B={hb.get(header)!r}")
        if isinstance(ba, bytes) or isinstance(bb, bytes):
            if isinstance(ba, bytes) and isinstance(bb, bytes) and ha.get("content-type") == "application/zip":
                pass
            elif ba != bb:
                lines.append(f"bytes: A={str(ba)[:200]!r} B={str(bb)[:200]!r}")
        else:
            lines += diff(ma.value(ba), mb.value(bb))
        state = f" {ba['status']}" if isinstance(ba, dict) and isinstance(ba.get("status"), str) else ""
        label = f"== {name}: {sa}{state}"
        if lines:
            print(label)
            for line in lines:
                print("   " + line)
            differing += 1
        elif os.environ.get("W5B_VERBOSE"):
            print(label + " same")
    print(f"== responses: {len(flow_a.log)} compared, {differing} differ")
    problems = 0
    if "export_zip" in extra_a and "export_zip" in extra_b:
        found = compare_archives("export archive", extra_a["export_zip"], extra_b["export_zip"], start_ms, start_rfc)
        for problem in found:
            print("== " + problem)
        problems += len(found)
    since = start.isoformat().replace("+00:00", "Z")
    diffh = "/tmp/w5/diffh-w5b"
    subprocess.check_call(["go", "build", "-o", diffh, "./server/tools/diffharness"], cwd=ROOT)
    # The two ZIP writers differ in header bytes, so the size of an export differs; every other column is compared.
    config = json.load(open(os.path.join(HERE, "..", "config.json")))
    # Scheduled jobs (mail DNS checks, send sweeps) carry the start time of each process.
    config["ignore_columns"] += ["workspace_exports.size_bytes", "jobs.available_at", "jobs.scheduled_for",
                                 "jobs.schedule_id", "jobs.attempt_count"]
    os.makedirs(work, exist_ok=True)
    config_path = os.path.join(work, "dbdiff-config.json")
    json.dump(config, open(config_path, "w"))
    code = subprocess.call([diffh, "dbdiff", "--since", since, "--config", config_path, stores[0], stores[1]])
    if not args.keep:
        shutil.rmtree(work, ignore_errors=True)
    if args.pg_template:
        for store in stores:
            if not args.keep:
                psql("DROP DATABASE IF EXISTS " + store[3:] + " WITH (FORCE)")
    sys.exit(1 if differing or problems or code else 0)


if __name__ == "__main__":
    main()
