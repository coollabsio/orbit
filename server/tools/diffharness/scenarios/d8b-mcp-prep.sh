#!/usr/bin/env bash
# Builds the base databases of the d8b-mcp*.json and d8b-api-tokens.json scenarios (MCP, API tokens). The base holds live sessions
# with known tokens; scenarios send them as `Authorization: Bearer ${tok_<user>}`.
#
#   d8b-mcp-prep.sh sqlite   # /tmp/d8b-mcp/base.sqlite from data/orbit.sqlite (dev seed)
#   d8b-mcp-prep.sh pg       # Postgres template go_d8b_mcp_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay, and the folder with the dev seed's raw mail to pass as --attachments.
# D8B_MCP_DIR (default /tmp/d8b-mcp) and D8B_MCP_TPL (default go_d8b_mcp_tpl) change the output places. Users: owner (test@example.com), admin (mcpadmin@example.com),
# member (mcpmember@example.com), outsider (mcpoutsider@example.com, owner of the workspace ${other_ws}, which has
# the project ${other_project}).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=${D8B_MCP_TPL:-go_d8b_mcp_tpl}
dir=${D8B_MCP_DIR:-/tmp/d8b-mcp}
other_ws=01a23dc1-0000-7000-8000-0000000d8c01
other_project=01a23dc1-0000-7000-8000-0000000d8c02

declare -A tokens=(
  [owner]=d8b-mcp-owner-session-token-00000000000000000000000000000000000
  [admin]=d8b-mcp-admin-session-token-00000000000000000000000000000000000
  [member]=d8b-mcp-member-session-token-00000000000000000000000000000000000
  [outsider]=d8b-mcp-outsider-session-token-000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-0000000d8ca1|mcpadmin@example.com|admin"
  [member]="01a23dc1-0000-7000-8000-0000000d8ca2|mcpmember@example.com|member"
  [outsider]="01a23dc1-0000-7000-8000-0000000d8ca3|mcpoutsider@example.com|"
)
# seedmember is the dev seed's member, who reads the shared Support mailbox and has a personal one.
declare -A emails=([owner]=test@example.com [seedmember]=member@example.com)
# API tokens: key -> "scopes|all_projects|service account name|creator". A token with all_projects=0 gets the
# workspace's first project. The bearer value is orb_d8b_<key>.
declare -A api=(
  [full]="tasks:read tasks:write docs:read docs:write chat:read mail:read mail:write|1||owner"
  [read]="tasks:read|0||owner"
  [docs]="docs:read|0||owner"
  [svc]="tasks:read tasks:write|1|MCP Bot|owner"
  [import]="tasks:read tasks:write tasks:import|1||owner"
  [memberfull]="tasks:read tasks:write docs:read docs:write chat:read mail:read mail:write|1||member"
  [expired]="tasks:read|1||owner"
  [mailread]="mail:read|1||owner"
  [mailsvc]="mail:read mail:write|1|Mail Bot|owner"
  [seedmember]="tasks:read mail:read mail:write|1||seedmember"
)

# sql_rows DIALECT WORKSPACE: the users, memberships, sessions and the outsider's workspace to add.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin member outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key mcp', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8cb$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  # The seed's queued jobs (mail.ingest on Postgres) hold worker slots and delay the deliveries on one side.
  echo "DELETE FROM job_attempts WHERE job_id IN (SELECT id FROM jobs WHERE state = 'queued');"
  echo "DELETE FROM jobs WHERE state = 'queued';"
  local outsider_id=${extra[outsider]%%|*}
  [ "$dialect" = pg ] && echo "BEGIN; SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$other_ws', 'Elsewhere', '01a23dc1-0000-7000-8000-0000000d8cb9', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8cb9', '$other_ws', '$outsider_id', 'owner', $now, $now);"
  [ "$dialect" = pg ] && echo "COMMIT;"
  echo "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) VALUES ('$other_project', '$other_ws', 'Far', 'FAR', '#123456', $now, $now);"
  n=0
  for key in owner admin member outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000d8cc$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

api_rows() {
  local dialect=$1 ws=$2 now=1764800000000 n=0
  local project
  project=$3
  for key in full read docs svc import memberfull expired mailread mailsvc seedmember; do
    IFS='|' read -r scopes all svc creator <<<"${api[$key]}"
    local token="orb_d8b_$key" hash blob tid account=NULL expires=NULL creator_email
    tid="01a23dc1-0000-7000-8000-0000000d8cd$n"
    hash=$(printf '%s' "$token" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    creator_email=${emails[$creator]}
    if [ -n "$svc" ]; then
      account="'01a23dc1-0000-7000-8000-0000000d8ce$n'"
      echo "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) SELECT $account, '$ws', '$svc', id, $now FROM users WHERE email = '$creator_email';"
    fi
    [ "$key" = expired ] && expires=1764800000001
    echo "INSERT INTO api_tokens (id, workspace_id, project_id, name, token_hash, token_prefix, scopes, created_by, created_at, service_account_id, expires_at, all_projects) SELECT '$tid', '$ws', NULL, 'd8b $key', $blob, '${token:0:12}', '$scopes', id, $now, $account, $expires, $all FROM users WHERE email = '$creator_email';"
    if [ "$all" = 0 ]; then
      echo "INSERT INTO api_token_projects (token_id, project_id) VALUES ('$tid', '$project');"
    fi
    n=$((n + 1))
  done
}

# version_rows WORKSPACE: a doc with one stored version (the seed has no docs, and a version is only stored after
# the snapshot interval), for restore_doc_version: ${vpage} and ${vver}.
vpage=01a23dc1-0000-7000-8000-0000000d8cf0
vver=01a23dc1-0000-7000-8000-0000000d8cf1
version_rows() {
  local ws=$1 now=1764800000000 old
  old='[{"children":[],"content":[{"styles":{},"text":"Planted old text","type":"text"}],"id":"01a23dc1-0000-7000-8000-0000000d8cf2","props":{"backgroundColor":"default","textAlignment":"left","textColor":"default"},"type":"paragraph"}]'
  new='[{"children":[],"content":[{"styles":{},"text":"Planted new text","type":"text"}],"id":"01a23dc1-0000-7000-8000-0000000d8cf2","props":{"backgroundColor":"default","textAlignment":"left","textColor":"default"},"type":"paragraph"}]'
  echo "INSERT INTO pages (id, workspace_id, title, content_json, content_text, position, creator_id, updated_by, version, created_at, updated_at, teamspace_id, kind) SELECT '$vpage', '$ws', 'Planted doc', '$new', 'Planted new text', 100, id, id, 2, $now, $now, (SELECT id FROM teamspaces WHERE workspace_id = '$ws' ORDER BY position, id LIMIT 1), 'page' FROM users WHERE email = 'test@example.com';"
  echo "INSERT INTO page_versions (id, workspace_id, page_id, title, icon, content_json, kind, created_by, created_at) SELECT '$vver', '$ws', '$vpage', 'Planted doc', NULL, '$old', 'auto', id, $((now - 1000)) FROM users WHERE email = 'test@example.com';"
}

# mail_rows WORKSPACE: a suppressed address, so that check_mail_draft and send_mail_draft list one.
mail_rows() {
  echo "INSERT INTO mail_suppressions (workspace_id, address, reason, detail, created_at) VALUES ('$1', 'bounced@example.net', 'hard_bounce', NULL, 1764800000000);"
}

print_vars() {
  printf -- '--var ws=%s --var project=%s --var other_ws=%s --var other_project=%s --var vpage=%s --var vver=%s' "$1" "$project" "$other_ws" "$other_project" "$vpage" "$vver"
  for key in owner admin member outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p "$dir"
  rm -rf "$dir/base.sqlite" "$dir/attachments"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $dir/base.sqlite"
  cp -r "$root/data/attachments" "$dir/attachments"
  ws=$(sqlite3 "$dir/base.sqlite" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  project=$(sqlite3 "$dir/base.sqlite" "SELECT id FROM projects WHERE workspace_id = '$ws' ORDER BY created_at, id LIMIT 1")
  { echo "PRAGMA foreign_keys = OFF;"; sql_rows sqlite "$ws"; api_rows sqlite "$ws" "$project"; version_rows "$ws"; mail_rows "$ws"; } | sqlite3 "$dir/base.sqlite"
  echo "snapshot: $dir/base.sqlite" >&2
  echo "attachments: $dir/attachments" >&2
  print_vars "$ws"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  mkdir -p "$dir"
  rm -rf "$dir/pg-attachments"
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" ORBIT_ATTACHMENTS_PATH="$dir/pg-attachments" \
    "$root/target/debug/orbit" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  project=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM projects WHERE workspace_id = '$ws' ORDER BY created_at, id LIMIT 1")
  { sql_rows pg "$ws"; api_rows pg "$ws" "$project"; version_rows "$ws"; mail_rows "$ws"; } | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  echo "attachments: $dir/pg-attachments" >&2
  print_vars "$ws"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
