#!/usr/bin/env python3
"""Writes tools.json from the Rust server's tools/list: the tool definitions in Rust's order, byte for byte, and
the scope each tool needs (mcp.rs required_scope), found by listing the tools of one token per scope.

    gen_tools.py BASE.sqlite RUST_BIN PORT

BASE is a copy of the dev seed (d8b-mcp-prep.sh sqlite writes one). The Rust server runs on PORT with a copy of it.
"""
import hashlib, json, os, shutil, sqlite3, subprocess, sys, tempfile, time, urllib.request

base, binary, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
SCOPES = ["tasks:read", "tasks:write", "docs:read", "docs:write", "chat:read", "mail:read", "mail:write"]
work = tempfile.mkdtemp(prefix="d8b-gen-")
db = os.path.join(work, "db.sqlite")
shutil.copy(base, db)
con = sqlite3.connect(db)
ws = con.execute("SELECT workspace_id FROM projects ORDER BY created_at LIMIT 1").fetchone()[0]
owner = con.execute("SELECT user_id FROM memberships WHERE workspace_id = ? AND role = 'owner'", (ws,)).fetchone()[0]
for i, scope in enumerate(SCOPES + [" ".join(SCOPES)]):
    token = "orb_gen_all" if " " in scope else "orb_gen_" + scope.replace(":", "_")
    con.execute("INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, scopes, created_by, "
                "created_at, all_projects) VALUES (?, ?, ?, ?, ?, ?, ?, 1764800000000, 1)",
                ("01a23dc1-0000-7000-8000-0000000d8f%02d" % i, ws, "gen %d" % i,
                 hashlib.sha256(token.encode()).digest(), token[:12], scope, owner))
con.commit()
con.close()
env = dict(os.environ)
pid = subprocess.run("ss -ltnp | grep ':24011 ' | grep -oP 'pid=\\K[0-9]+' | head -1", shell=True,
                     capture_output=True, text=True).stdout.strip()
for kv in open(f"/proc/{pid}/environ", "rb").read().split(b"\0"):
    if kv.startswith(b"ORBIT_"):
        k, _, v = kv.decode().partition("=")
        env[k] = v
env.pop("ORBIT_DATABASE_URL", None)
env.update(ORBIT_DATABASE_PATH=db, ORBIT_ATTACHMENTS_PATH=work + "/att", ORBIT_BACKUPS_PATH=work + "/bk")
server = subprocess.Popen([binary, "serve", "--listen", f"127.0.0.1:{port}", "--origin", f"http://127.0.0.1:{port}"],
                          env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
try:
    for _ in range(100):
        try:
            urllib.request.urlopen(f"http://127.0.0.1:{port}/health/ready")
            break
        except Exception:
            time.sleep(0.2)

    def tools(token):
        request = urllib.request.Request(f"http://127.0.0.1:{port}/mcp", method="POST",
                                         data=b'{"jsonrpc":"2.0","id":1,"method":"tools/list"}',
                                         headers={"Authorization": "Bearer " + token,
                                                  "Content-Type": "application/json",
                                                  "Accept": "application/json, text/event-stream"})
        body = urllib.request.urlopen(request).read().decode()
        return json.loads(body)["result"]["tools"], body

    full_token = "orb_gen_all"
    lists = {scope: [t["name"] for t in tools("orb_gen_" + scope.replace(":", "_"))[0]] for scope in SCOPES}
    full, _ = tools(full_token)
    out = []
    for tool in full:
        holders = [scope for scope in SCOPES if tool["name"] in lists[scope]]
        scope = None if len(holders) == len(SCOPES) else holders[0]
        out.append({"scope": scope, "tool": tool})
    assert len({t["tool"]["name"] for t in out}) == len(out)
    target = os.path.join(os.path.dirname(os.path.abspath(__file__)), "tools.json")
    with open(target, "w") as f:
        f.write("[\n")
        f.write(",\n".join(json.dumps(t, ensure_ascii=False, separators=(",", ":")) for t in out))
        f.write("\n]\n")
    print(f"{len(out)} tools -> {target}")
finally:
    server.terminate()
    server.wait()
    shutil.rmtree(work)
