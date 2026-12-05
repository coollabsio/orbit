#!/usr/bin/env bash
# Plants the fixed data of d3-tasks-read.json in a copy of the D3 base (run d3-prep.sh first). The tasks, trash
# and audit rows have fixed ids and times, so page cursors (which hold a task's id and sort value) are the same
# bytes on both sides of a replay.
#
#   d3-tasks-read-prep.sh sqlite   # /tmp/d3/core-reads.sqlite from /tmp/d3/base.sqlite
#   d3-tasks-read-prep.sh pg       # Postgres template go_d3_core_reads_tpl from go_d3_template
#
# Projects: RD (public), HID (private, only owners and admins see it), GONE (in the trash). Tasks: RD-1 Alpha,
# RD-2 beta (also reached as GEN-77), RD-3 Gamma with sub-issue RD-4 Delta (assigned to the member, labelled),
# RD-5 epsilon (done), RD-10 Orphan (sub-issue of HID-1); in the trash RD-6 with its child RD-7, RD-8, HID-2,
# and RD-9 trashed 29 days ago; GONE-1 in the trashed project.
set -euo pipefail
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d3_core_reads_tpl

plant() {
  local ws=$1 now
  now=$(date +%s%3N)
  local t=$((now - 3600000)) old=$((now - 29 * 86400000)) c=1764000000000
  local owner="(SELECT id FROM users WHERE email = 'test@example.com')"
  local member="(SELECT id FROM users WHERE email = 'member@example.com')"
  local p=01a23dc1-0000-7000-8000-00000000e
  cat <<SQL
INSERT INTO projects (id, workspace_id, name, project_key, color, private, created_at, updated_at, deleted_at) VALUES
 ('${p}001', '$ws', 'Reads', 'RD', '#112233', 0, $c, $c, NULL),
 ('${p}004', '$ws', 'Hidden', 'HID', '#223344', 1, $c, $c, NULL),
 ('${p}006', '$ws', 'Gone', 'GONE', '#334455', 0, $c, $c, $((t - 500)));
INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, created_at, updated_at) VALUES
 ('${p}002', '$ws', '${p}001', 'Todo', '', '#000000', 'unstarted', 0, $c, $c),
 ('${p}003', '$ws', '${p}001', 'Done', '', '#00ff00', 'completed', 1, $c, $c),
 ('${p}005', '$ws', '${p}004', 'Todo', '', '#000000', 'unstarted', 0, $c, $c),
 ('${p}007', '$ws', '${p}006', 'Todo', '', '#000000', 'unstarted', 0, $c, $c);
INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) VALUES
 ('${p}008', '$ws', '${p}001', 'Bug', '#ff0000', $c, $c);
SQL
  # id, project, status, title, priority, position, parent, due, estimate, deleted, created
  local rows=(
    "101|001|002|Alpha|urgent|1|NULL|1767225600000|2|NULL|1"
    "102|001|002|beta|low|2|NULL|NULL|NULL|NULL|2"
    "103|001|002|Gamma|high|3|NULL|1769904000000|5|NULL|3"
    "104|001|002|Delta|none|4|'${p}103'|NULL|NULL|NULL|4"
    "105|001|003|epsilon|medium|5|NULL|1767225600000|1|NULL|5"
    "106|001|002|Trashed root|none|6|NULL|NULL|NULL|$t|6"
    "107|001|002|Trashed child|none|7|'${p}106'|NULL|NULL|$t|7"
    "108|001|002|Trashed alone|none|8|NULL|NULL|NULL|$((t - 1000))|8"
    "109|001|002|Old trashed|none|9|NULL|NULL|NULL|$old|9"
    "110|004|005|Secret|high|10|NULL|NULL|NULL|NULL|10"
    "111|004|005|Secret trashed|none|11|NULL|NULL|NULL|$((t - 2000))|11"
    "112|006|007|In gone project|none|12|NULL|NULL|NULL|NULL|12"
    "113|001|002|Orphan|none|13|'${p}110'|NULL|NULL|NULL|13"
  )
  for row in "${rows[@]}"; do
    IFS='|' read -r id project status title priority position parent due estimate deleted created <<<"$row"
    echo "INSERT INTO tasks (id, workspace_id, project_id, status_id, title, priority, position, creator_id, parent_task_id, due_at, estimate, deleted_at, created_at, updated_at) VALUES ('${p}$id', '$ws', '${p}$project', '${p}$status', '$title', '$priority', $position, $owner, $parent, $due, $estimate, $deleted, $((c + created * 1000)), $((c + created * 1000)));"
  done
  # The D3 sessions were last active at a fixed past time; a server's session sweep may drop them as idle.
  cat <<SQL
UPDATE sessions SET last_activity_at = $now WHERE id LIKE '01a23dc1-0000-7000-8000-00000000d3c%';
INSERT INTO task_assignees (task_id, membership_id, user_id) SELECT '${p}104', id, user_id FROM memberships WHERE workspace_id = '$ws' AND user_id = $member;
INSERT INTO task_labels (task_id, label_id) VALUES ('${p}104', '${p}008');
INSERT INTO task_number_aliases (project_id, number, task_id) SELECT id, 77, '${p}102' FROM projects WHERE workspace_id = '$ws' AND project_key = 'GEN';
INSERT INTO audit_events (id, workspace_id, actor_id, action, outcome, resource_type, resource_id, request_id, metadata_json, occurred_at) VALUES
 ('${p}201', '$ws', $member, 'task.deleted', 'success', 'task', '${p}106', 'reads-seed', '{}', $t),
 ('${p}211', '$ws', $owner, 'task.created', 'success', 'task', '${p}101', 'reads-seed', '{}', $((t - 7200000 + 1000))),
 ('${p}212', '$ws', $owner, 'task.updated', 'success', 'task', '${p}101', 'reads-seed', '{"fields":["title"]}', $((t - 7200000 + 2000))),
 ('${p}213', '$ws', $member, 'task.updated', 'success', 'task', '${p}101', 'reads-seed', '{"fields":["priority"]}', $((t - 7200000 + 3000))),
 ('${p}214', '$ws', NULL, 'task.updated', 'success', 'task', '${p}101', 'reads-seed', '{"api_token_id":"x"}', $((t - 7200000 + 4000))),
 ('${p}215', '$ws', $owner, 'task.created', 'success', 'task', '${p}102', 'reads-seed', '{}', $((t - 7200000 + 5000))),
 ('${p}216', '$ws', $owner, 'task.created', 'success', 'task', '${p}110', 'reads-seed', '{}', $((t - 7200000 + 6000)));
SQL
}

case "${1:-}" in
sqlite)
  rm -f /tmp/d3/core-reads.sqlite
  sqlite3 -readonly /tmp/d3/base.sqlite ".backup /tmp/d3/core-reads.sqlite"
  ws=$(sqlite3 /tmp/d3/core-reads.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  plant "$ws" | sqlite3 /tmp/d3/core-reads.sqlite
  echo "snapshot: /tmp/d3/core-reads.sqlite" >&2
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" -c "CREATE DATABASE $tpl TEMPLATE go_d3_template" >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  plant "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
tokens="--var tok_owner=d3-owner-session-token-0000000000000000000000000000000000000000"
tokens+=" --var tok_member=d3-member-session-token-000000000000000000000000000000000000000"
tokens+=" --var tok_admin=d3-admin-session-token-0000000000000000000000000000000000000000"
tokens+=" --var tok_guest=d3-guest-session-token-0000000000000000000000000000000000000000"
tokens+=" --var tok_outsider=d3-outsider-session-token-00000000000000000000000000000000000"
echo "--var ws=$ws $tokens"
