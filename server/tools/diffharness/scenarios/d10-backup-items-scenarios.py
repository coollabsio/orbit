#!/usr/bin/env python3
"""Writes d10-backup-items.json: list a backup's workspaces and items, and restore pages and tasks from it, with every
error. Base: d10-backup-items-prep.sh (sqlite or pg), whose flags hold the backup id and the item ids.

    python3 d10-backup-items-scenarios.py DIR
"""
import json
import os
import sys

OWNER = {"authorization": "Bearer ${tok_owner}"}
ADMIN = {"authorization": "Bearer ${tok_admin}"}
# A POST without credentials meets the origin check first; an unknown token reaches the handler.
BOGUS = {"authorization": "Bearer d10bi-unknown-token"}
MISSING = "01a23dc1-0000-7000-8000-0000000c0ffe"  # a UUIDv7 no row or backup has
BACKUP = "/api/v1/admin/backups/${backup}/workspaces"
ITEMS = BACKUP + "/${ws}/items"
RESTORE = BACKUP + "/${ws}/restore"
WS = "/api/v1/workspaces/${ws}"

steps = []


def http(method, path, header=OWNER, body=None, text=None, capture=None):
    step = {"kind": "http", "method": method, "path": path}
    if header is not None:
        step["header"] = dict(header)
    if body is not None:
        step["json"] = body
    if text is not None:
        step["text"] = text
        step.setdefault("header", {})["content-type"] = "application/json"
    if capture:
        step["capture"] = capture
    steps.append(step)


# Workspaces of the backup.
for header in (None, ADMIN, OWNER):
    http("GET", BACKUP, header=header)
http("GET", f"/api/v1/admin/backups/{MISSING}/workspaces")
http("GET", "/api/v1/admin/backups/not%20a%20backup/workspaces")
http("GET", "/api/v1/admin/backups/..%2Fsnapshots/workspaces")
http("POST", BACKUP)
# A backup that fails verification.
http("GET", "/api/v1/admin/backups/${broken}/workspaces")
http("GET", "/api/v1/admin/backups/${broken}/workspaces/${ws}/items?kind=page")
http("POST", "/api/v1/admin/backups/${broken}/workspaces/${ws}/restore", body={"kind": "page", "id": "${bi_root}"})

# Items: the query is read before the session.
for query in ("kind=page", "kind=task", "kind=page&q=%20ROOT%20", "kind=page&q=", "kind=task&q=bi",
              "kind=page&q=leaf", "kind=page&q=%C3%A9", "", "kind=bogus", "kind=page&extra=1", "kind=page&kind=task",
              "kind=Page"):
    http("GET", ITEMS + ("?" + query if query else ""))
http("GET", ITEMS)
http("GET", ITEMS, header=None)
http("GET", ITEMS + "?kind=page", header=None)
http("GET", ITEMS + "?kind=page", header=ADMIN)
http("GET", f"{BACKUP}/{MISSING}/items?kind=page")
http("GET", BACKUP + "/${side_ws}/items?kind=page")
http("GET", f"{BACKUP}/not-an-id/items?kind=task")
http("GET", f"/api/v1/admin/backups/{MISSING}/workspaces/${{ws}}/items?kind=page")

# Restore: the body is read before the session.
http("POST", RESTORE, header=BOGUS, text="{")
http("POST", RESTORE, header=BOGUS, body={"kind": "page"})
http("POST", RESTORE, header=BOGUS, body={"kind": "page", "id": "${bi_root}"})
http("POST", RESTORE, header=ADMIN, body={"kind": "page", "id": "${bi_root}"})
http("POST", RESTORE, text="{")
http("POST", RESTORE, body={"kind": "folder", "id": "${bi_root}"})
http("POST", RESTORE, body={"kind": "page"})
http("POST", RESTORE, body={"kind": "page", "id": "${bi_root}", "extra": 1})
http("POST", RESTORE, body={"kind": "page", "id": "${bi_root}", "include_children": "yes"})
http("POST", RESTORE, body={"kind": "page", "id": "${bi_root}", "include_children": None})
http("POST", RESTORE, body={"kind": "page", "id": MISSING})
http("POST", RESTORE, body={"kind": "page", "id": "nope"})
http("POST", RESTORE, body={"kind": "page", "id": "${bi_task}"})
http("POST", RESTORE, body={"kind": "task", "id": "${bi_root}"})
http("POST", f"{BACKUP}/{MISSING}/restore", body={"kind": "page", "id": "${bi_root}"})
http("POST", f"{BACKUP}/nope/restore", body={"kind": "page", "id": "nope"})
http("POST", BACKUP + "/${side_ws}/restore", body={"kind": "page", "id": "${bi_root}"})
# The page's teamspace was deleted after the backup.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_team_page}"})
http("POST", f"/api/v1/admin/backups/{MISSING}/workspaces/${{ws}}/restore", body={"kind": "page", "id": "${bi_root}"})

# A page with its sub-pages and a file goes back under its live parent; the file is shared.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_root}", "include_children": True},
     capture={"new_root": "/id"})
http("GET", WS + "/pages/${new_root}")
# Without its children; a second copy.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_root}"}, capture={"new_root2": "/id"})
# A purged page: its file's bytes come from the snapshot.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_gone}", "include_children": True},
     capture={"new_gone": "/id"})
http("GET", WS + "/pages/${new_gone}")
# A database with its properties, views, rows and values.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_db}"}, capture={"new_db": "/id"})
http("GET", WS + "/databases/${new_db}")
# A purged row goes back into its live database with the values that still fit.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_first}"}, capture={"new_first": "/id"})
http("GET", WS + "/databases/${bi_db}")
# A trashed tree comes back with the pages trashed together with it.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_trashed}", "include_children": True})
# A private page goes back to its owner's private space.
http("POST", RESTORE, body={"kind": "page", "id": "${bi_private}"}, capture={"new_private": "/id"})
http("GET", WS + "/pages/${new_private}")
http("GET", WS + "/pages")
# A task: status, labels and milestone by name, members only, its own files.
http("POST", RESTORE, body={"kind": "task", "id": "${bi_task}", "include_children": True},
     capture={"new_task": "/id"})
http("GET", WS + "/tasks/${new_task}")
http("POST", RESTORE, body={"kind": "task", "id": "${bi_temp_task}"})
# The listing still shows the snapshot.
http("GET", ITEMS + "?kind=page&q=bi")

scenario = {"version": 1, "name": "d10-backup-items",
            "description": "Hand-written: backup workspaces, items and restores of pages and tasks, with every error "
                           f"({len(steps)} steps). Base: d10-backup-items-prep.sh.",
            "origin": "http://127.0.0.1:8888", "steps": steps}
with open(os.path.join(sys.argv[1], "d10-backup-items.json"), "w") as out:
    json.dump(scenario, out, indent=1, ensure_ascii=False)
    out.write("\n")
