#!/usr/bin/env python3
"""End-to-end parity of the Obsidian and Orbit imports (D9a): runs the same imports on Rust (A) and Go (B), each on
a copy of one base database, waits for the jobs, and compares every response (ids, times and request ids masked)
and then the final database rows with `diffh dbdiff`.

    d9a-e2e.py --base /tmp/d2b/base-any.sqlite --go /tmp/d9a/orbit-go [--rust target/debug/orbit] [--keep]
    d9a-e2e.py --pg-template go_d2b_tpl_any --go /tmp/d9a/orbit-go     # Postgres: copies go_d9a_e2e_a/_b

The base comes from `d2b-prep.sh sqlite any` (or `d2b-prep.sh pg any` for the template) (users with known session tokens). The Notion import cannot run here:
the Rust binary only talks to api.notion.com.
"""
import argparse
import datetime
import io
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import time
import urllib.request
import uuid
import zipfile

ROOT = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], cwd=os.path.dirname(__file__), text=True).strip()
WS = None
TOKEN = "d2b-owner-session-token-000000000000000000000000000000000000000"
ORIGIN = "http://127.0.0.1:8888"
PG = "postgres://orbit:orbit@127.0.0.1:15432"
OWNED = {"ORBIT_DATABASE_PATH", "ORBIT_DATABASE_URL", "ORBIT_PUBLIC_ORIGIN", "ORBIT_ATTACHMENTS_PATH",
         "ORBIT_BACKUPS_PATH", "ORBIT_PORT", "ORBIT_BIND", "ORBIT_METRICS_LISTEN"}


def psql(sql, db="orbit"):
    subprocess.check_call(["psql", f"{PG}/{db}", "-q", "-c", sql])


def dev_env(port=24011):
    out = subprocess.check_output(["ss", "-ltnpH", f"sport = :{port}"], text=True)
    pid = re.search(r"pid=(\d+)", out).group(1)
    env = {"PATH": os.environ["PATH"], "HOME": os.environ["HOME"]}
    for entry in open(f"/proc/{pid}/environ", "rb").read().split(b"\0"):
        name, _, value = entry.decode().partition("=")
        if name.startswith("ORBIT_") and name not in OWNED and not name.startswith(("ORBIT_DEV_", "ORBIT_TEST_")):
            env[name] = value
    return env


class Server:
    def __init__(self, name, binary, base, port, work, pg_template=None):
        self.name, self.url = name, f"http://127.0.0.1:{port}"
        self.dir = os.path.join(work, name)
        os.makedirs(os.path.join(self.dir, "attachments"))
        os.makedirs(os.path.join(self.dir, "backups"))
        env = dev_env()
        if pg_template:
            self.pg = f"go_d9a_e2e_{name}"
            psql(f"DROP DATABASE IF EXISTS {self.pg}")
            psql(f"CREATE DATABASE {self.pg} TEMPLATE {pg_template}")
            env["ORBIT_DATABASE_URL"] = f"{PG}/{self.pg}"
            self.store, database = "pg:" + self.pg, []
        else:
            self.db = os.path.join(self.dir, "orbit.sqlite")
            subprocess.check_call(["sqlite3", "-readonly", base, f".backup '{self.db}'"])
            self.store, database = self.db, ["--database", self.db]
        env["ORBIT_PUBLIC_ORIGIN"] = ORIGIN
        env["RUST_MIN_STACK"] = str(64 << 20)  # the debug build overflows the default stack in orbit.import
        self.log = open(os.path.join(self.dir, "server.log"), "w")
        self.proc = subprocess.Popen(
            [binary, *database, "--attachments", os.path.join(self.dir, "attachments"), "--backups",
             os.path.join(self.dir, "backups"), "serve", "--listen", f"127.0.0.1:{port}", "--origin", ORIGIN],
            env=env, stdout=self.log, stderr=self.log, start_new_session=True)
        deadline = time.time() + 90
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
            self.proc.wait(30)

    def call(self, method, path, body=None, multipart=None):
        headers = {"origin": ORIGIN, "authorization": "Bearer " + TOKEN}
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            headers["content-type"] = "application/json"
        if multipart is not None:
            name, payload = multipart
            data = (b"--b0undary\r\nContent-Disposition: form-data; name=\"file\"; filename=\"" + name.encode() +
                    b"\"\r\nContent-Type: application/zip\r\n\r\n" + payload + b"\r\n--b0undary--\r\n")
            headers["content-type"] = "multipart/form-data; boundary=b0undary"
        request = urllib.request.Request(self.url + path, data=data, method=method, headers=headers)
        try:
            with urllib.request.urlopen(request, timeout=60) as response:
                status, raw = response.status, response.read()
        except urllib.error.HTTPError as error:
            status, raw = error.code, error.read()
        try:
            return status, json.loads(raw) if raw else None
        except ValueError:
            return status, raw.decode(errors="replace")


UUID = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}")
RFC = re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z")


class Masker:
    def __init__(self, start_ms):
        self.ids, self.start = {}, start_ms

    def id_new(self, value):
        try:
            ms = int(value.replace("-", "")[:12], 16)
        except ValueError:
            return False
        return ms >= self.start

    def text(self, value):
        value = UUID.sub(lambda m: self.ids.setdefault(m.group(0), f"<id:{len(self.ids)}>")
                         if self.id_new(m.group(0)) else m.group(0), value)
        return RFC.sub(lambda m: "<time>" if m.group(0) >= START_RFC else m.group(0), value)

    def value(self, v, key=None):
        if isinstance(v, dict):
            return {k: self.value(x, k) for k, x in v.items() if k != "request_id"}
        if isinstance(v, list):
            return [self.value(x) for x in v]
        if isinstance(v, str):
            return self.text(v)
        if isinstance(v, int) and not isinstance(v, bool) and v >= self.start and v < self.start + 86400000 * 400:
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


def vault_zip():
    root = os.path.join(ROOT, "server/internal/obsidian/testdata/vault")
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as archive:
        for folder, _, files in sorted(os.walk(root)):
            for name in sorted(files):
                full = os.path.join(folder, name)
                info = zipfile.ZipInfo(os.path.relpath(full, root), date_time=(2026, 1, 1, 0, 0, 0))
                archive.writestr(info, open(full, "rb").read())
    return out.getvalue()


def wait(server, path, busy):
    deadline = time.time() + 180
    while time.time() < deadline:
        status, body = server.call("GET", path)
        if status != 200 or body.get("status") not in busy:
            return status, body
        time.sleep(0.5)
    return status, body


def flow(server, log):
    """The same calls on one server; log gets (name, status, body) at each settled state."""
    ws = f"/api/v1/workspaces/{WS}"
    record = lambda name, result: log.append((name, *result))
    # Obsidian: upload, scan, tree, start into private pages, wait, then the error paths.
    obs = ws + "/imports/obsidian"
    status, created = server.call("POST", obs, multipart=("vault.zip", vault_zip()))
    record("obsidian upload", (status, created))
    oid = created["id"]
    record("obsidian scanned", wait(server, f"{obs}/{oid}", ("scanning",)))
    status, tree = server.call("GET", f"{obs}/{oid}?include=tree")
    record("obsidian tree", (status, tree))
    record("obsidian start", server.call("POST", f"{obs}/{oid}/start",
                                         {"selection": {"all": True}, "destination": {"private": True}}))
    record("obsidian done", wait(server, f"{obs}/{oid}", ("queued", "importing")))
    record("obsidian list", server.call("GET", obs))
    record("obsidian start again", server.call("POST", f"{obs}/{oid}/start",
                                               {"selection": {"all": True}, "destination": {"private": True}}))
    record("obsidian cancel completed", server.call("POST", f"{obs}/{oid}/cancel"))
    record("obsidian not a zip", server.call("POST", obs, multipart=("vault.zip", b"not a zip")))
    status, bad = server.call("POST", obs, multipart=("vault.zip", b"not a zip"))
    if status == 201:
        record("obsidian not a zip settled", wait(server, f"{obs}/{bad['id']}", ("scanning",)))
    # A second vault, selected by path, under a parent page; cancelled before it starts.
    status, second = server.call("POST", obs, multipart=("vault.zip", vault_zip()))
    sid = second["id"]
    record("obsidian second scanned", wait(server, f"{obs}/{sid}", ("scanning",)))
    record("obsidian second bad path", server.call("POST", f"{obs}/{sid}/start",
                                                   {"selection": {"paths": ["nope.md"]}, "destination": {"private": True}}))
    record("obsidian second cancel", server.call("POST", f"{obs}/{sid}/cancel"))
    # Orbit: the full and the personal export made by the Rust server.
    orb = ws + "/imports/orbit"
    for kind in ("full", "personal"):
        data = open(os.path.join(ROOT, f"server/internal/orbitimport/testdata/{kind}-export.zip"), "rb").read()
        status, created = server.call("POST", orb + "/upload", multipart=(f"{kind}.zip", data))
        record(f"orbit {kind} upload", (status, created))
        iid = created["id"]
        record(f"orbit {kind} read", wait(server, f"{orb}/{iid}", ("fetching", "reading", "scanning")))
        status, detail = server.call("GET", f"{orb}/{iid}?include=tree")
        record(f"orbit {kind} tree", (status, detail))
        tree = detail.get("tree") or {}
        selection = {
            "project_ids": [p["id"] for p in tree.get("projects", [])],
            "teamspace_ids": [t["id"] for t in tree.get("teamspaces", [])],
            "include_private_pages": True,
            "include_custom_pages": True,
            "channel_ids": [c["id"] for c in tree.get("channels", [])],
        }
        if kind == "personal":
            # A personal export refuses projects, teamspaces and custom pages.
            record("orbit personal start with projects", server.call("POST", f"{orb}/{iid}/start",
                                                                     {"selection": selection}))
            selection.update(project_ids=[], teamspace_ids=[], include_custom_pages=False)
        record(f"orbit {kind} start", server.call("POST", f"{orb}/{iid}/start", {"selection": selection}))
        record(f"orbit {kind} done", wait(server, f"{orb}/{iid}", ("queued", "importing")))
        record(f"orbit {kind} start again", server.call("POST", f"{orb}/{iid}/start", {"selection": selection}))
    record("orbit list", server.call("GET", orb))
    record("orbit bad url", server.call("POST", orb, {"url": "ftp://x", "token": "t"}))
    record("orbit unknown", server.call("GET", orb + "/01a23dc1-0000-7000-8000-0000000000ff"))


def main():
    global WS, START_RFC
    parser = argparse.ArgumentParser()
    parser.add_argument("--base")
    parser.add_argument("--pg-template")
    parser.add_argument("--go", required=True)
    parser.add_argument("--rust", default=os.path.join(ROOT, "target/debug/orbit"))
    parser.add_argument("--keep", action="store_true")
    args = parser.parse_args()
    query = "SELECT id FROM workspaces ORDER BY created_at LIMIT 1"
    if args.pg_template:
        WS = subprocess.check_output(["psql", f"{PG}/{args.pg_template}", "-Atc", query], text=True).strip()
    else:
        WS = subprocess.check_output(["sqlite3", args.base, query], text=True).strip()
    work = "/tmp/d9a/e2e"
    shutil.rmtree(work, ignore_errors=True)
    start = datetime.datetime.now(datetime.timezone.utc)
    START_RFC = start.strftime("%Y-%m-%dT%H:%M:%S")
    start_ms = int(start.timestamp() * 1000)
    logs, stores = {}, {}
    for name, binary, port in (("a", args.rust, 24230), ("b", args.go, 24231)):
        server = Server(name, binary, args.base, port, work, args.pg_template)
        stores[name] = server.store
        logs[name] = []
        try:
            flow(server, logs[name])
            time.sleep(1)
        finally:
            server.stop()
    differing = 0
    ma, mb = Masker(start_ms), Masker(start_ms)
    for (name, sa, ba), (_, sb, bb) in zip(logs["a"], logs["b"]):
        lines = [f"status: A={sa} B={sb}"] if sa != sb else []
        lines += diff(ma.value(ba), mb.value(bb))
        state = f" {ba['status']}" if isinstance(ba, dict) and isinstance(ba.get("status"), str) else ""
        print(f"== {name}: {sa}{state}" + ("" if lines else " same"))
        for line in lines:
            print("   " + line)
        differing += bool(lines)
    print(f"== responses: {len(logs['a'])} compared, {differing} differ")
    since = start.isoformat().replace("+00:00", "Z")
    diffh = "/tmp/d9a/diffh"
    subprocess.check_call(["go", "build", "-o", diffh, "./server/tools/diffharness"], cwd=ROOT)
    code = subprocess.call([diffh, "dbdiff", "--since", since, stores["a"], stores["b"]])
    if not args.keep:
        shutil.rmtree(work, ignore_errors=True)
        if args.pg_template:
            for store in stores.values():
                psql("DROP DATABASE IF EXISTS " + store[3:])
    sys.exit(1 if differing or code else 0)


START_RFC = ""
if __name__ == "__main__":
    main()
