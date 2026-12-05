#!/usr/bin/env python3
"""State for d10-backup-items*.json, written through a running Rust server (d10-backup-items-prep.sh runs it).

  d10-backup-items-seed.py before URL TOKEN WS MEMBER PROJECT   # items that go into the backup; prints KEY=VALUE
  d10-backup-items-seed.py after URL TOKEN WS VARS_FILE   # changes after the backup (purges, a deleted property)
"""
import json
import sys
import urllib.request
import uuid

PNG = bytes.fromhex(
    "89504e470d0a1a0a0000000d4948445200000001000000010806000000"
    "1f15c4890000000d49444154789c63f80f00000101000518d84e0000000049454e44ae426082")
# Other bytes, so the file gets its own blob.
PNG2 = PNG + b"\x00"

url, token, ws = sys.argv[2], sys.argv[3], sys.argv[4]


def call(method, path, body=None, status=None, raw=None, content_type=None):
    data = raw
    headers = {"Authorization": "Bearer " + token}
    if body is not None:
        data = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if content_type:
        headers["Content-Type"] = content_type
    request = urllib.request.Request(url + path, data=data, method=method, headers=headers)
    try:
        with urllib.request.urlopen(request) as response:
            code, text = response.status, response.read()
    except urllib.error.HTTPError as error:
        code, text = error.code, error.read()
    if status is not None and code != status:
        sys.exit(f"{method} {path}: {code} {text[:300]!r}")
    return json.loads(text) if text else None


def upload(path, name, data):
    boundary = "d10bi-" + uuid.uuid4().hex
    body = (f"--{boundary}\r\nContent-Disposition: form-data; name=\"file\"; filename=\"{name}\"\r\n"
            f"Content-Type: image/png\r\n\r\n").encode() + data + f"\r\n--{boundary}--\r\n".encode()
    return call("POST", path, raw=body, content_type="multipart/form-data; boundary=" + boundary, status=201)


pages = f"/api/v1/workspaces/{ws}/pages"


def page(title, parent=None, **extra):
    return call("POST", pages, {"title": title, "parent_id": parent, **extra}, 201)["id"]


def patch_page(page_id, changes):
    changes["expected_version"] = call("GET", f"{pages}/{page_id}", status=200)["version"]
    call("PATCH", f"{pages}/{page_id}", changes, 200)


def trash(page_id):
    version = call("GET", f"{pages}/{page_id}", status=200)["version"]
    call("DELETE", f"{pages}/{page_id}?expected_version={version}", status=204)


def purge(page_id):
    trash(page_id)
    version = call("GET", f"{pages}/trash/{page_id}", status=200)["page"]["version"]
    call("DELETE", f"{pages}/{page_id}/permanent?expected_version={version}", status=204)


def text_block(text):
    return {"type": "paragraph", "content": [{"type": "text", "text": text, "styles": {}}]}


def before():
    out = {}
    parent = page("BI Parent")
    root = page("BI Root", parent)
    child = page("BI Child", root)
    page("BI Child two", root)
    file_url = upload(f"{pages}/{root}/files", "pixel.png", PNG)["url"]
    patch_page(root, {"icon": "📘", "cover_url": file_url, "content": [
        {"type": "image", "props": {"url": file_url}},
        {"type": "paragraph", "content": [{"type": "link", "href": f"/docs/{child}",
                                           "content": [{"type": "text", "text": "child", "styles": {}}]}]},
        text_block("old words"),
    ]})
    gone = page("BI Gone")
    gone_url = upload(f"{pages}/{gone}/files", "other.png", PNG2)["url"]
    patch_page(gone, {"content": [{"type": "image", "props": {"url": gone_url}}]})
    trashed = page("BI Trashed tree")
    page("BI Trashed leaf", trashed)
    early = page("BI Early leaf", trashed)
    trash(early)
    trash(trashed)
    private = page("BI Private", private=True)
    team = call("POST", f"/api/v1/workspaces/{ws}/teamspaces", {"name": "BI Team"}, 201)["id"]
    team_page = page("BI Team page", teamspace_id=team)

    db = call("POST", pages, {"kind": "database", "title": "BI Tasks DB"}, 201)["id"]
    base = f"/api/v1/workspaces/{ws}/databases/{db}"
    priority = call("POST", f"{base}/properties", {"name": "Priority", "type": "select", "config": {
        "options": [{"name": "High"}, {"name": "Low"}]}}, 201)
    high = priority["config"]["options"][0]["id"]
    done = call("POST", f"{base}/properties", {"name": "Done", "type": "checkbox"}, 201)["id"]
    call("POST", f"{base}/views", {"name": "By priority", "type": "board", "config": {
        "columns": [{"property_id": priority["id"], "width": 120, "hidden": False},
                    {"property_id": done, "width": 80, "hidden": True}],
        "sorts": [{"property_id": priority["id"], "direction": "desc"}], "group_by": priority["id"]}}, 201)
    first = call("POST", f"{base}/rows", {"title": "BI First", "values": {priority["id"]: high, done: True}}, 201)
    call("POST", f"{base}/rows", {"title": "BI Second", "values": {priority["id"]: None, done: False}}, 201)
    host = page("BI Host")
    linked = call("POST", f"{base}/links", {"host_page_id": host}, 201)
    call("PATCH", f"{base}/views/{linked['views'][0]['id']}?link_id={linked['link']['id']}", {"name": "Linked"}, 200)

    member, project_id = sys.argv[5], sys.argv[6]
    status = call("GET", f"/api/v1/workspaces/{ws}/projects/{project_id}/statuses", status=200)["items"][1]["id"]
    labels = f"/api/v1/workspaces/{ws}/projects/{project_id}/labels"
    bug = call("POST", labels, {"name": "bi-bug", "color": "#ff0000"}, 201)["id"]
    call("POST", labels, {"name": "bi-other", "color": "#00ff00"}, 201)
    task = call("POST", f"/api/v1/workspaces/{ws}/tasks", {
        "project_id": project_id, "status_id": status, "title": "BI Broken sign-in",
        "description": "Steps to reproduce", "priority": "high", "label_ids": [bug],
        "assignee_ids": [call("GET", "/api/v1/auth/me", status=200)["id"], member],
        "due_start_at": "2026-11-20T00:00:00Z", "due_at": "2026-12-01T00:00:00Z"}, 201)
    attachment = upload(f"/api/v1/workspaces/{ws}/tasks/{task['id']}/attachments?inline=1", "log.png", PNG)
    file_url = f"/api/v1/workspaces/{ws}/tasks/{task['id']}/attachments/{attachment['id']}/download"
    task = call("PATCH", f"/api/v1/workspaces/{ws}/tasks/{task['id']}", {
        "expected_version": task["version"],
        "description_json": [text_block("Steps to reproduce"), {"type": "image", "props": {"url": file_url}}]}, 200)
    temp = call("POST", f"/api/v1/workspaces/{ws}/projects", {"name": "BI Temp", "key": "BIT", "color": "#abcdef"},
                201)["id"]
    temp_status = call("GET", f"/api/v1/workspaces/{ws}/projects/{temp}/statuses", status=200)["items"][0]["id"]
    temp_task = call("POST", f"/api/v1/workspaces/{ws}/tasks", {
        "project_id": temp, "status_id": temp_status, "title": "BI Temporary"}, 201)["id"]
    out.update(bi_team=team, bi_team_page=team_page, bi_parent=parent, bi_root=root, bi_child=child, bi_gone=gone, bi_trashed=trashed, bi_private=private,
               bi_db=db, bi_done=done, bi_first=first["id"], bi_task=task["id"], bi_bug=bug, bi_project=project_id,
               bi_temp=temp, bi_temp_task=temp_task)
    for key, value in out.items():
        print(f"{key}={value}")


def after():
    values = dict(line.strip().split("=", 1) for line in open(sys.argv[5]) if "=" in line)
    purge(values["bi_gone"])
    purge(values["bi_first"])
    call("DELETE", f"/api/v1/workspaces/{ws}/databases/{values['bi_db']}/properties/{values['bi_done']}", status=204)
    patch_page(values["bi_root"], {"title": "BI Root changed", "content": []})
    purge(values["bi_team_page"])
    teamspaces = call("GET", f"/api/v1/workspaces/{ws}/teamspaces", status=200)
    teamspaces = teamspaces["items"] if isinstance(teamspaces, dict) else teamspaces
    version = next(t["version"] for t in teamspaces if t["id"] == values["bi_team"])
    call("DELETE", f"/api/v1/workspaces/{ws}/teamspaces/{values['bi_team']}?expected_version={version}", status=204)


{"before": before, "after": after}[sys.argv[1]]()
