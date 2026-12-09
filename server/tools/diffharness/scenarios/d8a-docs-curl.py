#!/usr/bin/env python3
"""Runs the curl examples of docs/public-api.md, as written, against Rust and Go and compares the answers.

Each side gets a copy of the d8a-core-prep.sh SQLite base and a token with every scope but
workspace:export:personal. The script fills the doc's variables (ORBIT_URL, ORBIT_WS, PROJECT_ID, …), maps the
doc's sample task ENG-12 to a task it makes, and puts the live version in place of the sample version
4503599627370495. It prints the statuses of every example on both sides and the first body difference.

    d8a-docs-curl.py RUST_BIN GO_BIN [BASE_SQLITE]     # ports 24210 (Rust) and 24211 (Go)
"""
import hashlib
import json
import os
import re
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import time
import urllib.request

ROOT = subprocess.check_output(["git", "-C", os.path.dirname(os.path.abspath(__file__)), "rev-parse",
                                "--show-toplevel"], text=True).strip()
TOKEN = "orb_d8ad_docs_token_00000000000000000000000000000000"
SAMPLE_VERSION = "4503599627370495"


def examples():
    """The ```bash blocks of docs/public-api.md that call curl, with their line numbers."""
    blocks, current = [], None
    for number, line in enumerate(open(os.path.join(ROOT, "docs/public-api.md")), 1):
        if line.startswith("```"):
            if current is None:
                current, lang, start = [], line[3:].strip(), number
            else:
                if lang == "bash" and any("curl" in l for l in current):
                    blocks.append((start, "".join(current)))
                current = None
        elif current is not None:
            current.append(line)
    return blocks


def dev_env():
    """ORBIT_* of the dev server on port 24011, without its database, files and ports (never printed)."""
    out = subprocess.check_output(["ss", "-ltnpH", "sport = :24011"], text=True)
    pid = re.search(r"pid=(\d+)", out).group(1)
    env = {"PATH": os.environ["PATH"], "HOME": os.environ["HOME"]}
    for entry in open(f"/proc/{pid}/environ", "rb").read().split(b"\0"):
        name, _, value = entry.decode().partition("=")
        if name.startswith("ORBIT_") and not name.startswith(("ORBIT_DEV_", "ORBIT_TEST_")) and name not in (
                "ORBIT_DATABASE_PATH", "ORBIT_DATABASE_URL", "ORBIT_PUBLIC_ORIGIN", "ORBIT_ATTACHMENTS_PATH",
                "ORBIT_BACKUPS_PATH", "ORBIT_PORT", "ORBIT_BIND", "ORBIT_METRICS_LISTEN"):
            env[name] = value
    return env


class Side:
    def __init__(self, name, binary, port, base, work):
        self.name, self.url = name, f"http://127.0.0.1:{port}"
        self.dir = os.path.join(work, name)
        os.makedirs(os.path.join(self.dir, "attachments"))
        os.makedirs(os.path.join(self.dir, "backups"))
        database = os.path.join(self.dir, "orbit.sqlite")
        shutil.copy(base, database)
        connection = sqlite3.connect(database)
        self.ws = connection.execute("SELECT id FROM workspaces WHERE deleted_at IS NULL ORDER BY created_at").fetchone()[0]
        connection.execute(
            "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, "
            "scopes, all_projects) SELECT '01a23dc1-0000-7000-8000-0000000d8ad1', ?, 'docs', ?, ?, id, "
            "1764800000000, ?, 1 FROM users WHERE email = 'test@example.com'",
            (self.ws, hashlib.sha256(TOKEN.encode()).digest(), TOKEN[:12],
             "tasks:read tasks:write tasks:import docs:read docs:write chat:read mail:read mail:write "
             "workspace:export webhooks:manage"))
        connection.commit()
        connection.close()
        env = dict(dev_env(), ORBIT_PUBLIC_ORIGIN=self.url)
        self.log = open(os.path.join(self.dir, "server.log"), "w")
        self.process = subprocess.Popen(
            [binary, "--database", database, "--attachments", os.path.join(self.dir, "attachments"), "--backups",
             os.path.join(self.dir, "backups"), "serve", "--listen", f"127.0.0.1:{port}", "--origin", self.url],
            env=env, stdout=self.log, stderr=self.log, start_new_session=True)
        for _ in range(180):
            try:
                urllib.request.urlopen(self.url + "/health/live", timeout=1)
                break
            except Exception:
                time.sleep(0.5)
        else:
            raise SystemExit(f"{name} did not start; log: {self.log.name}")

    def api(self, method, path, body=None):
        request = urllib.request.Request(self.url + "/api/public/v1/workspaces/" + self.ws + path, method=method,
                                         data=None if body is None else json.dumps(body).encode(),
                                         headers={"Authorization": "Bearer " + TOKEN,
                                                  "Content-Type": "application/json"})
        with urllib.request.urlopen(request) as response:
            return json.loads(response.read() or b"null")

    def setup(self):
        """The ids the examples name."""
        project = self.api("GET", "/projects")["items"][0]["id"]
        status = self.api("GET", f"/projects/{project}/statuses")["items"][0]["id"]
        make = lambda title: self.api("POST", "/tasks", {"project_id": project, "status_id": status, "title": title})
        field = self.api("POST", "/task-fields", {"name": "Due review", "kind": "date"})["id"]
        self.api("PUT", f"/projects/{project}/fields", {"field_ids": [field]})
        parent = self.api("POST", "/docs", {"title": "Parent"})["id"]
        page = self.api("POST", "/docs", {"title": "Page", "markdown": "The launch date is set."})["id"]
        database = self.api("POST", "/databases", {"title": "Tracker", "properties": [
            {"name": "Status", "type": "select", "config": {"options": ["In progress", "Done"]}},
            {"name": "Owner", "type": "person"}, {"name": "Due", "type": "date"},
            {"name": "Type", "type": "select", "config": {"options": ["Dessert", "Main"]}}]})["id"]
        row = self.api("POST", f"/docs/{database}/rows", {"title": "Row", "values": {"Status": "In progress"}})["id"]
        sender = self.api("GET", "/mail/from-addresses")["items"][0]["address_id"]
        return {"ORBIT_URL": self.url, "ORBIT_TOKEN": TOKEN, "ORBIT_WS": self.url + "/api/public/v1/workspaces/" + self.ws,
                "PROJECT_ID": project, "STATUS_ID": status, "FIELD_ID": field, "PARENT_ID": parent, "PAGE_ID": page,
                "DATABASE_ID": database, "ROW_ID": row, "FROM": sender,
                "T12": make("Sample ENG-12")["identifier"], "T14": make("Sample ENG-14")["identifier"],
                "TDEL": make("Deleted sample")["identifier"], "TPERM": make("Purged sample")["identifier"]}

    def stop(self):
        os.killpg(self.process.pid, signal.SIGTERM)
        self.process.wait()


def prepare(text, block):
    """The example with the doc's samples replaced by live values."""
    text = text.replace("read -rs -p 'Orbit API token: ' ORBIT_TOKEN; echo\n", "")
    text = re.sub(r"export ORBIT_URL='[^']*'\n", "", text)
    text = text.replace('"status_id":"…"', '"status_id":"\'"$STATUS_ID"\'"')
    deleting = "DELETE" in text or "/restore" in text
    task = "$TPERM" if "permanent=true" in text else "$TDEL" if deleting else "$T12"
    text = text.replace("ENG-12", task).replace("ENG-14", "$T14")
    if "-F \"file=@" in text:
        # FILE is the id of the file the line before uploads.
        text = text.replace("\ncurl -sS -OJ", "\nFILE=$(command curl -sS \"$ORBIT_WS/tasks/$T12/attachments\" -H "
                            "\"Authorization: Bearer $ORBIT_TOKEN\" | jq -r '.items[0].id')\ncurl -sS -OJ")
    if SAMPLE_VERSION in text:
        what = "docs/$PAGE_ID" if "/docs/" in text else "tasks/" + task
        prelude = f'V=$(command curl -sS "$ORBIT_WS/{what}" -H "Authorization: Bearer $ORBIT_TOKEN" | jq .version)\n'
        if "/restore" in text:
            prelude = ('V=$(command curl -sS "$ORBIT_WS/tasks/trash?limit=100" -H "Authorization: Bearer $ORBIT_TOKEN"'
                       ' | jq ".items[] | select(.identifier == \\"$TDEL\\") | .version")\n')
        text = prelude + text.replace(SAMPLE_VERSION, "'\"$V\"'" if "'" in text.split(SAMPLE_VERSION)[0].split("-d")[-1]
                                      else "$V")
    return text


def run(side, env, blocks):
    results = []
    with tempfile.TemporaryDirectory() as scratch:
        open(os.path.join(scratch, "report.pdf"), "wb").write(b"%PDF-1.4\n%d8a\n")
        page = env["PAGE_ID"]
        for line, text in blocks:
            script = prepare(text, line)
            shell_env = dict(os.environ, **env)
            shell_env["PAGE_ID"] = page
            # curl writes each status to stderr, after its body on stdout.
            wrapped = "curl() { command curl -w '%{stderr}%{http_code}\\n' \"$@\"; }\n" + script
            done = subprocess.run(["bash", "-c", wrapped], cwd=scratch, env=shell_env, capture_output=True, text=True,
                                  timeout=60)
            statuses = re.findall(r"^(\d{3})$", done.stderr, re.M)
            results.append((line, statuses, done.stdout, done.stderr))
            if '"title":"Release notes"' in text:
                page = json.loads(done.stdout).get("id") or page
    return results


MASKS = [(re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}"), "<id>"),
         (re.compile(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d+)?Z"), "<time>"),
         (re.compile(r'"(version|current_version)":\d+'), r'"\1":<v>'),
         (re.compile(r"http://127\.0\.0\.1:\d+"), "<origin>"),
         (re.compile(r'"(request_id|cursor|next_cursor|token)":"[^"]*"'), r'"\1":"<x>"'),
         (re.compile(r'"signing_secret":"[^"]*"'), '"signing_secret":"<secret>"')]


def mask(text):
    for pattern, replacement in MASKS:
        text = pattern.sub(replacement, text)
    return text


def main():
    rust, go = sys.argv[1], sys.argv[2]
    base = sys.argv[3] if len(sys.argv) > 3 else "/tmp/d8a-content/base.sqlite"
    blocks = examples()
    work = tempfile.mkdtemp(prefix="d8a-docs-curl-")
    sides = []
    try:
        for name, binary, port in [("rust", rust, 24210), ("go", go, 24211)]:
            sides.append(Side(name, binary, port, base, work))
        outcome = [run(side, side.setup(), blocks) for side in sides]
    finally:
        for side in sides:
            side.stop()
    differ = 0
    for (line, rs, rout, rerr), (_, gs, gout, gerr) in zip(*outcome):
        same = rs == gs and mask(rout) == mask(gout)
        differ += not same
        print(f"{'ok  ' if same else 'DIFF'} line {line}: rust={rs} go={gs}")
        if not same or any(not s.startswith("2") for s in rs):
            print("   rust:", mask(rout)[:600], mask(rerr)[:200])
            print("   go:  ", mask(gout)[:600], mask(gerr)[:200])
    print(f"{len(blocks)} examples, {differ} differ; work: {work}")
    sys.exit(1 if differ else 0)


main()
