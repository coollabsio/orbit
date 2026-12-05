#!/usr/bin/env python3
"""Compares the workspace exports (D10) of the Rust and the Go server: the HTTP answers of the export routes and
the ZIP archives, entry by entry (diffharness compares binary bodies byte by byte, and two deflate encoders never
give the same bytes).

Server A (Rust) first writes rich content on a copy of the d10-export-prep.sh base: tasks with files, comments,
relations, time entries, field values, a trashed task, pages with files, a database, private pages, page comments,
chat with threads, reactions, a DM and private channels. That result is copied for A and B. Each side then runs
the same requests: errors (401, 403, 404, 409), a full export through the background job, the list, the download,
and a personal export (queued by SQL, as only the public API starts one). It compares statuses, JSON bodies (new ids,
times and sizes masked), download headers, the archive entry names and their order, the compression method and
mode of each entry and the unpacked content (times of the run masked), and the workspace_exports rows.

    python3 d10-export-compare.py sqlite|pg [--a-bin target/debug/orbit] [--b-bin /tmp/d10w-orbit]
        [--ports 24254,24255] [--keep] [--show]

Exit 0: same, 1: differences.
"""
import argparse
import datetime
import io
import json
import os
import re
import shutil
import sqlite3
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
PG = "postgres://orbit:orbit@127.0.0.1:15432"
ROOT = subprocess.run(["git", "-C", os.path.dirname(os.path.abspath(__file__)), "rev-parse", "--show-toplevel"],
                      capture_output=True, text=True, check=True).stdout.strip()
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


def psql(database, sql):
    return subprocess.run(["psql", f"{PG}/{database}", "-Atq", "-v", "ON_ERROR_STOP=1", "-c", sql],
                          capture_output=True, text=True, check=True).stdout


class Side:
    """A server's data: an SQLite file or a Postgres database, with its attachments and backups folders."""

    def __init__(self, folder, pg_database=None):
        self.folder, self.pg = folder, pg_database
        for sub in ("attachments", "backups"):
            os.makedirs(os.path.join(folder, sub), exist_ok=True)

    def args(self):
        args = ["--attachments", os.path.join(self.folder, "attachments"), "--backups",
                os.path.join(self.folder, "backups")]
        return args if self.pg else ["--database", os.path.join(self.folder, "orbit.sqlite")] + args

    def env(self):
        return {"ORBIT_DATABASE_URL": f"{PG}/{self.pg}"} if self.pg else {}

    def query(self, sql, params=()):
        if self.pg:
            for value in params:
                sql = sql.replace("?", "'" + str(value).replace("'", "''") + "'", 1)
            out = psql(self.pg, sql)
            return [tuple(line.split("|")) for line in out.splitlines() if line]
        with sqlite3.connect(os.path.join(self.folder, "orbit.sqlite"), timeout=30) as conn:
            rows = conn.execute(sql, params).fetchall()
            conn.commit()
            return [tuple("" if v is None else str(v) for v in row) for row in rows]


class Server:
    def __init__(self, name, binary, side, port, env):
        self.name, self.side = name, side
        self.url = f"http://127.0.0.1:{port}"
        self.log = open(os.path.join(side.folder, f"server-{name}.log"), "w")
        self.proc = subprocess.Popen(
            ["nice", binary] + side.args() + ["serve", "--listen", f"127.0.0.1:{port}", "--origin", ORIGIN],
            env={**env, **side.env(), "ORBIT_PUBLIC_ORIGIN": ORIGIN}, stdout=self.log, stderr=self.log)
        deadline = time.time() + 120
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
        data, headers = None, {}
        if token:
            headers["authorization"] = "Bearer " + token
        if body is not None:
            data, headers["content-type"] = json.dumps(body).encode(), "application/json"
        if raw is not None:
            data, headers["content-type"] = raw, content_type
        request = urllib.request.Request(self.url + path, data=data, method=method, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=120) as response:
                return response.status, {k.lower(): v for k, v in response.headers.items()}, response.read()
        except urllib.error.HTTPError as err:
            return err.code, {k.lower(): v for k, v in err.headers.items()}, err.read()


def text(value, **styles):
    return {"type": "text", "text": value, "styles": styles}


def block(kind, content=None, props=None, children=None):
    out = {"id": uuid.uuid4().hex[:12], "type": kind, "props": props or {}, "children": children or []}
    if content is not None:
        out["content"] = content
    return out


def build(server, v):
    """Writes the content to export on A (Rust)."""
    ws, owner, admin, member_id = v["ws"], v["tok_owner"], v["tok_admin"], v["member_id"]
    base = f"/api/v1/workspaces/{ws}"
    warnings = []

    def call(token, method, path, body=None, expect=(200, 201, 204), **kw):
        status, _, payload = server.call(token, method, base + path, body, **kw)
        if status not in expect:
            warnings.append(f"{method} {path}: {status} {payload[:200]!r}")
            return None
        return json.loads(payload) if payload else {}

    def upload(path, name, content_type, data, token=owner):
        boundary = "d10-export-boundary"
        raw = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\n"
               f"Content-Type: {content_type}\r\n\r\n").encode() + data + f"\r\n--{boundary}--\r\n".encode()
        return call(token, "POST", path, raw=raw, content_type=f"multipart/form-data; boundary={boundary}")

    project = call(owner, "POST", "/projects", {"name": "Export Core", "key": "EXP", "color": "#336699"})["id"]
    statuses = call(owner, "GET", f"/projects/{project}/statuses")
    statuses = statuses.get("items", statuses) if isinstance(statuses, dict) else statuses
    status = statuses[0]["id"]
    label = call(owner, "POST", f"/projects/{project}/labels", {"name": "Bug", "color": "#ff0000"})["id"]
    milestone = call(owner, "POST", f"/projects/{project}/milestones",
                     {"name": "M1", "description": "first", "target_at": "2027-01-15T00:00:00.000Z"})["id"]
    cycle = call(owner, "POST", f"/projects/{project}/cycles",
                 {"name": "Sprint", "starts_at": "2026-12-01T00:00:00.000Z", "ends_at": "2026-12-15T00:00:00.000Z"})
    field = call(owner, "POST", "/task-fields", {"name": "Size", "kind": "select",
                                                 "options": [{"name": "S", "color": "#00ff00"},
                                                             {"name": "L", "color": "#0000ff"}]})
    text_field = call(owner, "POST", "/task-fields", {"name": "Notes", "kind": "text"})
    gallery = call(owner, "GET", "/task-fields") or {}
    gallery = gallery.get("items", gallery) if isinstance(gallery, dict) else gallery
    time_field = next((f for f in gallery if f.get("kind") == "time_tracking"), None)
    call(owner, "PUT", f"/projects/{project}/fields",
         {"field_ids": [f["id"] for f in (field, text_field, time_field) if f]})
    task = call(owner, "POST", "/tasks", {
        "project_id": project, "status_id": status, "title": "Ship <the> export & more",
        "description": "Do **this** and <@" + member_id + ">", "priority": "high", "assignee_ids": [member_id],
        "label_ids": [label], "milestone_id": milestone, "cycle_id": cycle and cycle["id"], "estimate": 3,
        "due_at": "2027-02-01T00:00:00.000Z"})["id"]
    second = call(owner, "POST", "/tasks", {"project_id": project, "status_id": status, "title": "Second"})["id"]
    trashed = call(owner, "POST", "/tasks", {"project_id": project, "status_id": status, "title": "Trashed"})
    if field:
        call(owner, "PUT", f"/tasks/{task}/fields/{field['id']}", {"value": field["options"][1]["id"]})
    if text_field:
        call(owner, "PUT", f"/tasks/{task}/fields/{text_field['id']}", {"value": "  roomy  "})
    call(owner, "POST", f"/tasks/{task}/relations", {"type": "blocks", "task_id": second})
    comment = call(owner, "POST", f"/tasks/{task}/comments", {"body": "Hi <@" + member_id + ">, see the file"})
    call(owner, "POST", f"/tasks/{task}/time-entries", {"minutes": 30, "note": "work *done*", "billable": True})
    upload(f"/tasks/{task}/attachments", "shot one.png", "image/png", PNG)
    upload(f"/tasks/{task}/attachments", "notes.txt", "text/plain", b"plain notes\n" * 40)
    upload(f"/tasks/{second}/attachments", "same.png", "image/png", PNG)
    if comment:
        upload(f"/tasks/{task}/comments/{comment['id']}/attachments", "comment.txt", "text/plain", b"comment file")
    if trashed:
        call(owner, "DELETE", f"/tasks/{trashed['id']}?expected_version={trashed.get('version', 0)}")

    def page(token=owner, **body):
        return call(token, "POST", "/pages", body)["id"]

    roadmap = page(title="Roadmap / Q1?", icon="🚀")
    child = page(title="Child", parent_id=roadmap)
    tracker = page(title="Tracker", kind="database")
    after = page(title="After the database")
    diary = page(title="Diary", private=True)
    page(admin, title="Admin secret", private=True)
    image = upload(f"/pages/{roadmap}/files", "page shot.png", "image/png", PNG)
    call(owner, "PATCH", f"/pages/{roadmap}", {"expected_version": 0, "content": [
        block("heading", [text("Launch plan")], {"level": 1}),
        block("paragraph", [text("bold", bold=True), text(" & <tags> "), text("1.50")]),
        block("image", None, {"url": image and image["url"], "name": "page shot.png"}),
        block("page", [], {"pageId": child}),
    ]})
    call(owner, "PATCH", f"/pages/{after}", {"expected_version": 0, "content": [block("paragraph", [text("x")])]})
    call(owner, "PATCH", f"/pages/{diary}", {"expected_version": 0, "content": [block("paragraph", [text("dear")])]})
    call(owner, "POST", f"/databases/{tracker}/rows", {"title": "Row one"})
    thread = call(owner, "POST", f"/pages/{roadmap}/threads", {"body": [block("paragraph", [text("Looks good")])], "quote": "Launch"})
    if thread:
        call(admin, "POST", f"/pages/{roadmap}/threads/{thread['id']}/comments", {"body": [block("paragraph", [text("Agreed")])]})

    conversations = call(owner, "GET", "/chat/conversations")
    items = conversations.get("items", conversations) if isinstance(conversations, dict) else conversations
    general = next((c["id"] for c in items if c.get("kind") == "public"), None)
    if general:
        root = call(owner, "POST", f"/chat/conversations/{general}/messages",
                    {"body": "Hello <@" + member_id + "> & all", "nonce": "n1"})
        root = root and (root.get("result") or root)
        if root:
            call(owner, "POST", f"/chat/conversations/{general}/messages",
                 {"body": "a reply", "nonce": "n2", "thread_root_id": root["id"]})
            call(owner, "PUT", f"/chat/messages/{root['id']}/reactions/%F0%9F%8E%89")
            call(admin, "PUT", f"/chat/messages/{root['id']}/reactions/%F0%9F%8E%89")
    dm = call(owner, "POST", "/chat/dms", {"user_ids": [member_id]})
    dm = dm and (dm.get("result") or dm)
    if dm:
        call(owner, "POST", f"/chat/conversations/{dm['id']}/messages", {"body": "psst", "nonce": "n3"})
    private = call(owner, "POST", "/chat/conversations", {"name": "owners-only", "kind": "private"})
    private = private and (private.get("result") or private)
    if private:
        call(owner, "POST", f"/chat/conversations/{private['id']}/messages", {"body": "secret", "nonce": "n4"})
    call(admin, "POST", "/chat/conversations", {"name": "admins-only", "kind": "private"})
    call(owner, "POST", "/custom-pages", {"slug": "handbook", "name": "Handbook", "url": "https://example.com/h"})
    for warning in warnings:
        print(f"   build: {warning}")


TIME = re.compile(rb"\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z")
UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[0-9a-f]{4}-[0-9a-f]{12}")


def mask_times(data, since):
    def replace(match):
        value = datetime.datetime.strptime(match.group().decode(), "%Y-%m-%dT%H:%M:%S.%fZ")
        return b"<time>" if value.replace(tzinfo=datetime.timezone.utc).timestamp() >= since - 1 else match.group()
    return TIME.sub(replace, data)


def normalize_json(body, since, known):
    """Masks ids that the run made (not in known), times of the run and sizes."""
    text_value = mask_times(body, since).decode(errors="replace")
    ids = {}

    def replace(match):
        value = match.group()
        return value if value in known else ids.setdefault(value, f"<id:{len(ids)}>")
    text_value = UUID.sub(replace, text_value)
    try:
        value = json.loads(text_value)
    except ValueError:
        return text_value
    if isinstance(value, dict):
        for item in value.get("items", []) if isinstance(value.get("items"), list) else []:
            if isinstance(item, dict) and item.get("size_bytes") is not None:
                item["size_bytes"] = "<size>"
        value.pop("request_id", None)
        if value.get("size_bytes") is not None:
            value["size_bytes"] = "<size>"
    return value


def unpack(data, since):
    archive = zipfile.ZipFile(io.BytesIO(data))
    return [(info.filename, info.compress_type, info.external_attr >> 16, mask_times(archive.read(info), since))
            for info in archive.infolist()]


SHOW = False


def compare_archives(name, data_a, data_b, since):
    problems = []
    entries_a, entries_b = unpack(data_a, since), unpack(data_b, since)
    names_a, names_b = [e[0] for e in entries_a], [e[0] for e in entries_b]
    if names_a != names_b:
        problems.append(f"{name}: entries A={names_a} B={names_b}")
    for ea, eb in zip(entries_a, entries_b):
        if ea[0] != eb[0]:
            continue
        if ea[1:3] != eb[1:3]:
            problems.append(f"{name} {ea[0]}: method/mode A={ea[1:3]} B={eb[1:3]}")
        if ea[3] != eb[3]:
            problems.append(f"{name} {ea[0]}: content differs\n--- A\n{ea[3][:3000].decode(errors='replace')}\n"
                            f"--- B\n{eb[3][:3000].decode(errors='replace')}")
    print(f"   {name}: {len(entries_a)} entries, A {len(data_a)} bytes, B {len(data_b)} bytes")
    for entry in entries_a if SHOW else []:
        print(f"   --- {entry[0]} (method {entry[1]}, mode {entry[2]:o})\n{entry[3][:3000].decode(errors='replace')}")
    return problems


def wait_ready(side, export_id):
    for _ in range(600):
        rows = side.query("SELECT status FROM workspace_exports WHERE id = ?", (export_id,))
        if rows and rows[0][0] in ("ready", "failed"):
            return rows[0][0]
        time.sleep(0.2)
    return "timeout"


def queue_personal(side, ws, owner_id):
    export_id, job_id = str(uuid.uuid4()), str(uuid.uuid4())
    # A UUIDv7 is needed where the server parses the id: reuse the time part of a fresh v7-like value.
    millis = int(time.time() * 1000)
    export_id = f"{millis:012x}"[:8] + "-" + f"{millis:012x}"[8:] + "-7" + export_id[15:]
    job_id = f"{millis:012x}"[:8] + "-" + f"{millis:012x}"[8:] + "-7" + job_id[15:]
    payload = json.dumps({"export_id": export_id})
    side.query("INSERT INTO workspace_exports (id, workspace_id, requested_by, status, mode, created_at, expires_at) "
               "VALUES (?, ?, ?, 'queued', 'personal', ?, ?)",
               (export_id, ws, owner_id, millis, millis + 7 * 86400000))
    side.query("INSERT INTO jobs (id, workspace_id, kind, payload_json, state, priority, attempt_count, max_attempts, "
               "available_at, created_at, updated_at) VALUES (?, ?, 'workspace.export', ?, 'queued', 'normal', 0, 3, "
               "?, ?, ?)", (job_id, ws, payload, millis, millis, millis))
    return export_id


def flow(server, side, v, since):
    """The requests of one side: [(label, status, headers, body)] and the two archives."""
    ws = v["ws"]
    base = f"/api/v1/workspaces/{ws}/exports"
    out = []

    def step(label, token, method, path):
        status, headers, body = server.call(token, method, path)
        out.append((label, status, headers, body))
        return status, headers, body

    step("no session", None, "POST", base)
    step("member", v["tok_member"], "POST", base)
    step("outsider", v["tok_outsider"], "POST", base)
    step("bad workspace id", v["tok_owner"], "GET", "/api/v1/workspaces/not-an-id/exports")
    step("empty list", v["tok_owner"], "GET", base)
    _, _, created = step("create", v["tok_owner"], "POST", base)
    export_id = json.loads(created)["id"]
    step("second create", v["tok_owner"], "POST", base)
    step("download before ready", v["tok_owner"], "GET", f"{base}/{export_id}/download")
    out.append(("job", wait_ready(side, export_id), {}, b""))
    step("list", v["tok_owner"], "GET", base)
    step("admin list", v["tok_admin"], "GET", base)
    step("admin download", v["tok_admin"], "GET", f"{base}/{export_id}/download")
    step("bad export id", v["tok_owner"], "GET", f"{base}/nope/download")
    step("unknown export", v["tok_owner"], "GET", f"{base}/{ws}/download")
    _, _, full = step("download", v["tok_owner"], "GET", f"{base}/{export_id}/download")
    admin_export = json.loads(step("admin create", v["tok_admin"], "POST", base)[2])["id"]
    out.append(("admin job", wait_ready(side, admin_export), {}, b""))
    step("owner downloads the admin's", v["tok_owner"], "GET", f"{base}/{admin_export}/download")
    owner_id = side.query("SELECT id FROM users WHERE email = 'test@example.com'")[0][0]
    personal_id = queue_personal(side, ws, owner_id)
    out.append(("personal job", wait_ready(side, personal_id), {}, b""))
    step("personal not in the list", v["tok_owner"], "GET", base)
    with open(os.path.join(side.folder, "backups", "exports", ws, personal_id + ".zip"), "rb") as f:
        personal = f.read()
    rows = side.query("SELECT mode, status, location, CASE WHEN size_bytes > 0 THEN 1 ELSE 0 END, "
                      "CASE WHEN completed_at IS NULL THEN 0 ELSE 1 END FROM workspace_exports "
                      "ORDER BY created_at, mode")
    audit = side.query("SELECT action, resource_type, metadata_json FROM audit_events "
                       "WHERE action LIKE 'workspace.export%' ORDER BY action, resource_type, metadata_json")
    out.append(("workspace_exports rows", 0, {}, json.dumps(rows).encode()))
    out.append(("export audit rows", 0, {}, json.dumps(audit).encode()))
    return out, full, personal


HEADERS = ("content-type", "content-disposition", "cache-control", "x-content-type-options")


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["sqlite", "pg"])
    parser.add_argument("--a-bin", default=os.path.join(ROOT, "target/debug/orbit"))
    parser.add_argument("--b-bin", default="/tmp/d10w-orbit")
    parser.add_argument("--ports", default="24254,24255")
    parser.add_argument("--env-port", type=int, default=24011)
    parser.add_argument("--keep", action="store_true")
    parser.add_argument("--show", action="store_true", help="print A's archive entries")
    args = parser.parse_args()
    global SHOW
    SHOW = args.show
    v = dict(re.findall(r"--var (\w+)=(\S+)", open("/tmp/d10w/vars").read()))
    port_a, port_b = (int(p) for p in args.ports.split(","))
    env = dev_env(args.env_port)
    work = tempfile.mkdtemp(prefix="d10-export-")
    databases = []

    def make_side(name, template=None, copy_from=None):
        folder = os.path.join(work, name)
        if args.mode == "pg":
            database = f"go_d10_w_exp_{name}"
            psql("orbit", f"DROP DATABASE IF EXISTS {database}")
            psql("orbit", f"CREATE DATABASE {database} TEMPLATE {template}")
            databases.append(database)
            if copy_from:
                shutil.copytree(copy_from.folder, folder, ignore=shutil.ignore_patterns("*.log", "backups"))
            return Side(folder, database)
        if copy_from:
            shutil.copytree(copy_from.folder, folder, ignore=shutil.ignore_patterns("*.log", "backups"))
        else:
            os.makedirs(folder)
            subprocess.run(["sqlite3", "-readonly", "/tmp/d10w/base.sqlite", f".backup '{folder}/orbit.sqlite'"],
                           check=True)
        return Side(folder)

    problems = []
    try:
        seed = make_side("seed", template="go_d10_w_exp_tpl")
        writer = Server("seed", args.a_bin, seed, port_a, env)
        try:
            build(writer, v)
        finally:
            writer.stop()
        known = {row[0] for row in seed.query("SELECT id FROM users UNION SELECT id FROM workspaces")}
        side_a = make_side("a", template="go_d10_w_exp_seed", copy_from=seed)
        side_b = make_side("b", template="go_d10_w_exp_seed", copy_from=seed)
        since = time.time()
        server_a = Server("A", args.a_bin, side_a, port_a, env)
        server_b = Server("B", args.b_bin, side_b, port_b, env)
        try:
            out_a, full_a, personal_a = flow(server_a, side_a, v, since)
            out_b, full_b, personal_b = flow(server_b, side_b, v, since)
        finally:
            server_a.stop()
            server_b.stop()
        for (label, status_a, headers_a, body_a), (_, status_b, headers_b, body_b) in zip(out_a, out_b):
            if status_a != status_b:
                problems.append(f"{label}: status A={status_a} B={status_b}: {body_b[:300]!r}")
                continue
            if headers_a.get("content-type") == "application/zip":
                for header in HEADERS:
                    if headers_a.get(header) != headers_b.get(header):
                        problems.append(f"{label}: header {header} A={headers_a.get(header)!r} "
                                        f"B={headers_b.get(header)!r}")
                for side_name, headers, body in (("A", headers_a, body_a), ("B", headers_b, body_b)):
                    if headers.get("content-length") != str(len(body)):
                        problems.append(f"{label}: {side_name} content-length {headers.get('content-length')} "
                                        f"of {len(body)} bytes")
                continue
            norm_a, norm_b = normalize_json(body_a, since, known), normalize_json(body_b, since, known)
            if norm_a != norm_b:
                problems.append(f"{label}: body A={norm_a} B={norm_b}")
            print(f"   {label}: {status_a}")
        problems += compare_archives("full archive", full_a, full_b, since)
        problems += compare_archives("personal archive", personal_a, personal_b, since)
    finally:
        for database in databases:
            psql("orbit", f"DROP DATABASE IF EXISTS {database} WITH (FORCE)")
        if args.keep:
            print(f"work folder: {work}")
        else:
            shutil.rmtree(work)
    for problem in problems:
        print(f"== {problem}")
    print(f"== summary: {len(problems)} differences")
    sys.exit(1 if problems else 0)


main()
