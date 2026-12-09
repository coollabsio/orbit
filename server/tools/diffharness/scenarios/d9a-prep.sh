#!/usr/bin/env bash
# Builds the D9a base for d9a-notion.json: the d2b base (users owner, member, admin, guest, outsider with known
# session tokens) plus Notion imports in every state: ready with a tree (R, owner), completed with a report and
# items, one failed (C), failed (F), the member's ready import (M), and an importing run with progress (I). Tokens are
# NULL, so no step reaches api.notion.com (the Rust binary only talks to the real host). The Obsidian and Orbit imports
# need no seed: d9a-e2e.py runs them end to end.
#
#   d9a-prep.sh    # /tmp/d9a/base.sqlite; prints the --var flags for replay
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
vars=$("$here/d2b-prep.sh" sqlite any 2>/dev/null)
mkdir -p /tmp/d9a
base=/tmp/d9a/base.sqlite
rm -f "$base"
cp /tmp/d2b/base-any.sqlite "$base"
ws=$(sqlite3 "$base" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
owner=$(sqlite3 "$base" "SELECT id FROM users WHERE email = 'test@example.com'")
member=$(sqlite3 "$base" "SELECT id FROM users WHERE email = 'member@example.com'")
page=$(sqlite3 "$base" "SELECT id FROM pages WHERE workspace_id = '$ws' AND deleted_at IS NULL AND owner_id IS NULL ORDER BY created_at, id LIMIT 1")
t0=1767225600000 # 2026-01-01, before the run: compared as is
now=$(date +%s%3N) # ready imports expire after 24 h
p=01a23dc1-0000-7000-8000-00000d9a00
n1=11111111-1111-4111-8111-111111111111
n2=22222222-2222-4222-8222-222222222222
n3=33333333-3333-4333-8333-333333333333
tree="{\"nodes\":[{\"notion_id\":\"$n1\",\"kind\":\"page\",\"title\":\"Handbook\",\"icon\":\"📘\",\"parent_id\":null,\"child_count\":2},{\"notion_id\":\"$n2\",\"kind\":\"page\",\"title\":\"Onboarding\",\"icon\":null,\"parent_id\":\"$n1\",\"child_count\":0},{\"notion_id\":\"$n3\",\"kind\":\"database\",\"title\":\"Tasks\",\"icon\":null,\"parent_id\":\"$n1\",\"child_count\":0}],\"truncated\":false,\"incomplete\":false}"
report='{"skipped":{"breadcrumb":2},"lossy":{"synced_block":1},"unresolved_page_links":1,"missing_files":1,"truncated_blocks":0,"files_imported":3,"previously_imported":1,"databases_imported":1,"rows_truncated":0}'
cols="id, workspace_id, user_id, status, notion_workspace_name, tree_json, selection_json, target_private, total, done, failed, report_json, error, created_at, updated_at, started_at"
{
  echo "INSERT INTO notion_imports ($cols) VALUES ('${p}a1', '$ws', '$owner', 'ready', 'Acme Notion', '$tree', NULL, 0, 0, 0, 0, NULL, NULL, $now, $now, NULL);"
  echo "INSERT INTO notion_imports ($cols) VALUES ('${p}a2', '$ws', '$owner', 'completed', 'Acme Notion', '$tree', '{\"all\":true,\"notion_ids\":[],\"parent_page_id\":null}', 1, 3, 2, 1, '$report', NULL, $t0, $((t0 + 1000)), $t0);"
  echo "INSERT INTO notion_imports ($cols) VALUES ('${p}a3', '$ws', '$owner', 'failed', 'Acme Notion', '$tree', '{\"all\":true,\"notion_ids\":[],\"parent_page_id\":null}', 1, 1, 0, 0, NULL, 'The Notion token was revoked.', $t0, $((t0 + 2000)), $t0);"
  echo "INSERT INTO notion_imports ($cols) VALUES ('${p}a4', '$ws', '$member', 'ready', 'Member Notion', '$tree', NULL, 0, 0, 0, 0, NULL, NULL, $now, $((now + 3)), NULL);"
  echo "INSERT INTO notion_imports ($cols) VALUES ('${p}a5', '$ws', '$owner', 'importing', 'Acme Notion', '$tree', '{\"all\":false,\"notion_ids\":[\"$n1\"],\"parent_page_id\":\"$page\"}', 0, 3, 1, 0, '$report', NULL, $now, $now, $now);"
  ic="import_id, notion_id, kind, parent_notion_id, position, title, icon, page_id, status, error"
  echo "INSERT INTO notion_import_items ($ic) VALUES ('${p}a2', '$n1', 'page', NULL, 0, 'Handbook', '📘', '$page', 'done', NULL);"
  echo "INSERT INTO notion_import_items ($ic) VALUES ('${p}a2', '$n2', 'page', '$n1', 1, 'Onboarding', NULL, NULL, 'failed', 'Notion refused the page.');"
  echo "INSERT INTO notion_import_items ($ic) VALUES ('${p}a2', '$n3', 'database', '$n1', 2, 'Tasks', NULL, NULL, 'done', NULL);"
  echo "INSERT INTO notion_import_items ($ic) VALUES ('${p}a5', '$n1', 'page', NULL, 0, 'Handbook', '📘', NULL, 'created', NULL);"
  echo "INSERT INTO notion_import_items ($ic) VALUES ('${p}a5', '$n2', 'page', '$n1', 1, 'Onboarding', NULL, NULL, 'pending', NULL);"
} | sqlite3 "$base"
echo "snapshot: $base" >&2
echo "$vars --var page=$page"
