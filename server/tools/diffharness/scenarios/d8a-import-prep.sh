#!/usr/bin/env bash
# Builds the base databases for d8a-import.json (public API imports: tasks:import tokens, imported tasks and
# comments, external ids, setup writes, relations). The base is the dev seed plus an admin, a guest, a second
# project that the limited tokens are not approved for, web sessions and API tokens with known values.
#
#   d8a-import-prep.sh sqlite   # /tmp/w4a-s2/base.sqlite from data/orbit.sqlite (dev seed)
#   d8a-import-prep.sh pg       # Postgres template go_w4a_s2_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=${D8A_IMPORT_TPL:-go_w4a_s2_tpl}
out=${D8A_IMPORT_OUT:-/tmp/w4a-s2}

# Bearer values. sess_* are web sessions; the rest are API tokens.
declare -A secrets=(
  [sess_owner]=d8ai-owner-session-token-000000000000000000000000000000000000
  [sess_admin]=d8ai-admin-session-token-00000000000000000000000000000000000
  [tok_imp]=orbit_pat_d8ai_import_owner_00000000000000000000000000000000
  [tok_w]=orbit_pat_d8ai_write_owner_000000000000000000000000000000000
  [tok_adm]=orbit_pat_d8ai_import_admin_00000000000000000000000000000000
  [tok_mi]=orbit_pat_d8ai_import_member_0000000000000000000000000000000
  [tok_sai]=orbit_pat_d8ai_import_service_000000000000000000000000000000
  [tok_ri]=orbit_pat_d8ai_read_import_00000000000000000000000000000000
)
project_b=01a23dc1-0000-7000-8000-0000000d8ae1
status_b=01a23dc1-0000-7000-8000-0000000d8ae2
account=01a23dc1-0000-7000-8000-0000000d8ae3
admin=01a23dc1-0000-7000-8000-0000000d8ae4
admin_m=01a23dc1-0000-7000-8000-0000000d8ae5
guest=01a23dc1-0000-7000-8000-0000000d8ae6
guest_m=01a23dc1-0000-7000-8000-0000000d8ae7
task_b=01a23dc1-0000-7000-8000-0000000d8ae8

blob() { # blob DIALECT SECRET
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

# sql_rows DIALECT WORKSPACE PROJECT_A OWNER MEMBER
sql_rows() {
  local d=$1 ws=$2 pa=$3 owner=$4 member=$5 now=1764800000000 far=4102444800000
  echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$admin', 'admin-d8ai@example.com', 'admin-d8ai@example.com', 'Admin', 'x', $now, $now), ('$guest', 'guest-d8ai@example.com', 'guest-d8ai@example.com', 'Guest', 'x', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('$admin_m', '$ws', '$admin', 'admin', $now, $now), ('$guest_m', '$ws', '$guest', 'guest', $now, $now);"
  echo "INSERT INTO projects (id, workspace_id, name, project_key, color, version, created_at, updated_at, auto_close_parent, auto_close_sub_issues, task_counter, private, created_by) VALUES ('$project_b', '$ws', 'Other', 'OTI', '#ff0000', 0, $now, $now, 1, 1, 1, 0, '$owner');"
  echo "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, version, created_at, updated_at) VALUES ('$status_b', '$ws', '$project_b', 'Todo', '', '#8b8f98', 'unstarted', 0, 0, $now, $now);"
  echo "INSERT INTO tasks (id, workspace_id, project_id, status_id, number, title, description, priority, position, creator_id, version, created_at, updated_at) VALUES ('$task_b', '$ws', '$project_b', '$status_b', 1, 'Secret', '', 'none', 1024, '$owner', 0, $now, $now);"
  echo "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) VALUES ('$account', '$ws', 'Importer', '$owner', $now);"
  local n=0 key user
  for key in sess_owner sess_admin; do
    user=$owner
    [ "$key" = sess_admin ] && user=$admin
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8af$n', $(blob "$d" "${secrets[$key]}"), '$user', $now, $far, $far, $far);"
    n=$((n + 1))
  done
  # token: key | creator | service account | scopes | all_projects | limited project
  # tok_mi and tok_ri break the creation rules on purpose (a member's import token, import without write).
  local rows=(
    "tok_imp|$owner||tasks:read tasks:write tasks:import|0|$pa"
    "tok_w|$owner||tasks:read tasks:write|0|$pa"
    "tok_adm|$admin||tasks:read tasks:write tasks:import|0|$pa"
    "tok_mi|$member||tasks:read tasks:write tasks:import|0|$pa"
    "tok_sai|$owner|$account|tasks:read tasks:write tasks:import|0|$pa"
    "tok_ri|$owner||tasks:read tasks:import|0|$pa"
  )
  n=0
  local row creator sa scopes all limited tid sav
  for row in "${rows[@]}"; do
    IFS='|' read -r key creator sa scopes all limited <<<"$row"
    tid=01a23dc1-0000-7000-8000-0000000d8b0$n
    sav=NULL
    [ -n "$sa" ] && sav="'$sa'"
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, service_account_id, scopes, all_projects) VALUES ('$tid', '$ws', '$key', $(blob "$d" "${secrets[$key]}"), 'orbit_pat_d8ai', '$creator', $now, $sav, '$scopes', $all);"
    if [ -n "$limited" ]; then
      echo "INSERT INTO api_token_projects (token_id, project_id) VALUES ('$tid', '$limited');"
    fi
    n=$((n + 1))
  done
}

print_vars() {
  local ws=$1 pa=$2 member=$3
  printf -- '--var ws=%s --var pa=%s --var pb=%s --var member=%s --var admin=%s --var admin_m=%s --var guest=%s --var task_b=%s' \
    "$ws" "$pa" "$project_b" "$member" "$admin" "$admin_m" "$guest" "$task_b"
  for key in "${!secrets[@]}"; do printf -- ' --var %s=%s' "$key" "${secrets[$key]}"; done
  echo
}

lookup() { # lookup QUERY-FUNCTION
  ws=$($1 "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  pa=$($1 "SELECT id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY created_at LIMIT 1")
  owner=$($1 "SELECT user_id FROM memberships WHERE workspace_id = '$ws' AND role = 'owner'")
  member=$($1 "SELECT memberships.user_id FROM memberships JOIN users ON users.id = memberships.user_id WHERE workspace_id = '$ws' AND email = 'member@example.com'")
}

case "${1:-}" in
sqlite)
  mkdir -p "$out"
  rm -f "$out/base.sqlite"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $out/base.sqlite"
  q() { sqlite3 "$out/base.sqlite" "$1"; }
  lookup q
  sql_rows sqlite "$ws" "$pa" "$owner" "$member" | sqlite3 "$out/base.sqlite"
  echo "snapshot: $out/base.sqlite" >&2
  print_vars "$ws" "$pa" "$member"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  q() { psql "$pg_root/$tpl" -Atc "$1"; }
  lookup q
  sql_rows pg "$ws" "$pa" "$owner" "$member" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws" "$pa" "$member"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
