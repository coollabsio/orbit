#!/usr/bin/env bash
# Builds the D9b (Linear, Asana and Trello imports) base for the d9b-*.json scenarios: the d2b base (users owner,
# member, admin, guest, outsider with known session tokens) plus, for each source, imports in every state:
# ready (R, owner), completed with a report, items and a failed item (C, owner), failed (F, owner), the member's
# ready import (M), and for Linear an importing run that waits for a rate limit (I). Tokens are NULL, so no step
# reaches the source's API (the Rust binary only talks to the real hosts).
#
#   d9b-prep.sh sqlite   # /tmp/d9b/base.sqlite; prints the --var flags for replay
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
vars=$("$here/d2b-prep.sh" sqlite any 2>/dev/null)
mkdir -p /tmp/d9b
base=/tmp/d9b/base.sqlite
rm -f "$base"
cp /tmp/d2b/base-any.sqlite "$base"
ws=$(sqlite3 "$base" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
owner=$(sqlite3 "$base" "SELECT id FROM users WHERE email = 'test@example.com'")
member=$(sqlite3 "$base" "SELECT id FROM users WHERE email = 'member@example.com'")
project=$(sqlite3 "$base" "SELECT id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY created_at, id LIMIT 1")
task=$(sqlite3 "$base" "SELECT id FROM tasks WHERE project_id = '$project' AND deleted_at IS NULL ORDER BY id LIMIT 1")
t0=1767225600000 # 2026-01-01, before the run: compared as is
# ready imports expire after 24 h, so the live ones carry the prep time (also before the run)
now=$(date +%s%3N)
far=4102444800000

seed() { # source tree report item_kind task_kind id_column extra_cols extra_vals
  local s=$1 tree=$2 report=$3 pk=$4 tk=$5 col=$6 sel=$7
  local p=01a23dc1-0000-7000-8000-00000d9b
  local cols="id, workspace_id, user_id, status, ${s}_user_name, tree_json, selection_json, total, done, failed, report_json, error, created_at, updated_at, started_at"
  local who="'${s^} User'"
  local n
  case $s in linear) n=1;; asana) n=2;; trello) n=3;; esac
  echo "INSERT INTO ${s}_imports ($cols) VALUES ('${p}${n}0a1', '$ws', '$owner', 'ready', $who, '$tree', NULL, 0, 0, 0, NULL, NULL, $now, $now, NULL);"
  echo "INSERT INTO ${s}_imports ($cols) VALUES ('${p}${n}0a2', '$ws', '$owner', 'completed', $who, '$tree', '$sel', 3, 2, 1, '$report', NULL, $t0, $((t0 + 1000)), $t0);"
  echo "INSERT INTO ${s}_imports ($cols) VALUES ('${p}${n}0a3', '$ws', '$owner', 'failed', $who, '$tree', '$sel', 1, 0, 0, NULL, 'The import failed.', $t0, $((t0 + 2000)), $t0);"
  echo "INSERT INTO ${s}_imports ($cols) VALUES ('${p}${n}0a4', '$ws', '$member', 'ready', $who, '$tree', NULL, 0, 0, 0, NULL, NULL, $now, $((now + 3)), NULL);"
  if [ "$s" = trello ]; then
    echo "INSERT INTO trello_import_items (import_id, kind, trello_id, board_id, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$pk', 'src-1', 'src-1', 0, 'Source one', '$project', 'filled', NULL);"
    echo "INSERT INTO trello_import_items (import_id, kind, trello_id, board_id, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$tk', 'card-1', 'src-1', 1, 'A card', '$task', 'filled', NULL);"
    echo "INSERT INTO trello_import_items (import_id, kind, trello_id, board_id, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$tk', 'card-2', 'src-1', 2, 'Broken card', NULL, 'failed', 'Orbit refused the task.');"
  else
    echo "INSERT INTO ${s}_import_items (import_id, kind, $col, ${8}, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$pk', 'src-1', 'src-1', 0, 'Source one', '$project', 'filled', NULL);"
    echo "INSERT INTO ${s}_import_items (import_id, kind, $col, ${8}, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$tk', 'item-1', 'src-1', 1, 'A task', '$task', 'filled', NULL);"
    echo "INSERT INTO ${s}_import_items (import_id, kind, $col, ${8}, position, title, orbit_id, state, error) VALUES ('${p}${n}0a2', '$tk', 'item-2', 'src-1', 2, 'Broken task', NULL, 'failed', 'Orbit refused the task.');"
  fi
}

{
  seed linear '{"organization":"Acme","teams":[{"id":"t-eng","key":"ENG","name":"Engineering","issue_count":6,"archived":false},{"id":"t-old","key":"OLD","name":"Archive","issue_count":0,"archived":true}],"truncated":false}' \
    '{"comments_imported":2,"files_imported":2,"missing_files":1,"links_added":1,"relations_linked":4,"relations_skipped":2,"unmatched_assignees":1,"detached_sub_issues":1}' \
    team issue linear_id '{"team_ids":["t-eng"]}' team_id
  seed asana '{"workspaces":[{"gid":"100","name":"Acme","projects":[{"gid":"200","name":"Website","archived":false,"team_gid":"300","team_name":"Web"},{"gid":"201","name":"Old","archived":true,"team_gid":null,"team_name":null}]}],"truncated":false}' \
    '{"comments_imported":1,"files_imported":1,"missing_files":0,"links_added":2,"dependencies_linked":1}' \
    project task asana_gid '{"project_gids":["200"]}' project_gid
  seed trello '{"workspaces":[{"id":"o1","name":"Acme","boards":[{"id":"b1b1b1b1b1b1b1b1b1b1b1b1","name":"Website","archived":false,"card_count":3}]},{"id":null,"name":"Other boards","boards":[{"id":"b3b3b3b3b3b3b3b3b3b3b3b3","name":"Old","archived":true,"card_count":null}]}],"truncated":false}' \
    '{"comments_imported":3,"files_imported":1,"missing_files":1,"refused_files":1,"links_added":1,"checklists_added":2,"unmatched_members":1,"archived_lists_skipped":1,"archived_cards_skipped":4}' \
    board card trello_id '{"board_ids":["b1b1b1b1b1b1b1b1b1b1b1b1"]}' board_id
  # Linear: a run that waits out a rate limit until far in the future.
  echo "INSERT INTO linear_imports (id, workspace_id, user_id, status, linear_user_name, tree_json, selection_json, total, done, failed, created_at, updated_at, started_at, stage, expected, reading, waiting_until) VALUES ('01a23dc1-0000-7000-8000-00000d9b10a5', '$ws', '$owner', 'importing', 'Linear User', NULL, '{\"team_ids\":[\"t-eng\"]}', 3, 1, 0, $now, $now, $now, 'reading', 6, 3, $far);"
} | sqlite3 "$base"
echo "snapshot: $base" >&2
echo "$vars --var lin=01a23dc1-0000-7000-8000-00000d9b1 --var asa=01a23dc1-0000-7000-8000-00000d9b2 --var tre=01a23dc1-0000-7000-8000-00000d9b3"
