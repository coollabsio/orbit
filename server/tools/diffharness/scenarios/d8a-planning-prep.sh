#!/usr/bin/env bash
# Builds the base databases for the d8a-planning-*.json scenarios (public API: project setup, plans, fields, views,
# relations, time entries, notifications, bulk and reorder). The base is the dev seed plus a second project that the
# limited tokens are not approved for, two sessions and API tokens with known values.
#
#   d8a-planning-prep.sh sqlite   # /tmp/d8ab/base.sqlite from data/orbit.sqlite (dev seed)
#   d8a-planning-prep.sh pg       # Postgres template go_d8a_b_template (Rust migrate + seed)
#
# Both print the --var flags to pass to replay.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d8a_b_template
out=/tmp/d8ab

# Bearer values. sess_* are web sessions; the rest are API tokens.
declare -A secrets=(
  [sess_owner]=d8ab-owner-session-token-000000000000000000000000000000000000
  [sess_member]=d8ab-member-session-token-00000000000000000000000000000000000
  [tok_w]=orbit_pat_d8ab_write_limited_0000000000000000000000000000000
  [tok_r]=orbit_pat_d8ab_read_limited_00000000000000000000000000000000
  [tok_all]=orbit_pat_d8ab_write_all_000000000000000000000000000000000000
  [tok_sa]=orbit_pat_d8ab_service_account_00000000000000000000000000000
  [tok_m]=orbit_pat_d8ab_member_all_0000000000000000000000000000000000
  [tok_docs]=orbit_pat_d8ab_docs_only_000000000000000000000000000000000000
  [tok_rd]=orbit_pat_d8ab_read_docs_chat_all_000000000000000000000000000
)
project_b=01a23dc1-0000-7000-8000-0000000d8ab1
status_b=01a23dc1-0000-7000-8000-0000000d8ab2
account=01a23dc1-0000-7000-8000-0000000d8ab3

blob() { # blob DIALECT SECRET
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

# sql_rows DIALECT WORKSPACE PROJECT_A OWNER MEMBER
sql_rows() {
  local d=$1 ws=$2 pa=$3 owner=$4 member=$5 now=1764800000000 far=4102444800000
  echo "INSERT INTO projects (id, workspace_id, name, project_key, color, version, created_at, updated_at, auto_close_parent, auto_close_sub_issues, task_counter, private, created_by) VALUES ('$project_b', '$ws', 'Other', 'OTH', '#ff0000', 0, $now, $now, 1, 1, 0, 0, '$owner');"
  echo "INSERT INTO task_statuses (id, workspace_id, project_id, name, description, color, category, position, version, created_at, updated_at) SELECT '$status_b', '$ws', '$project_b', 'Todo', '', '#8b8f98', 'unstarted', 0, 0, $now, $now;"
  echo "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) VALUES ('$account', '$ws', 'Robot', '$owner', $now);"
  local n=0 key user
  for key in sess_owner sess_member; do
    user=$owner
    [ "$key" = sess_member ] && user=$member
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8ac$n', $(blob "$d" "${secrets[$key]}"), '$user', $now, $far, $far, $far);"
    n=$((n + 1))
  done
  # token: key | creator | service account | scopes | all_projects | limited project
  local rows=(
    "tok_w|$owner||tasks:write|0|$pa"
    "tok_r|$owner||tasks:read|0|$pa"
    "tok_all|$owner||tasks:write|1|"
    "tok_sa|$owner|$account|tasks:write|1|"
    "tok_m|$member||tasks:write|1|"
    "tok_docs|$owner||docs:read|0|"
    "tok_rd|$owner||tasks:read docs:read chat:read|1|"
  )
  n=0
  local row creator sa scopes all limited tid sav
  for row in "${rows[@]}"; do
    IFS='|' read -r key creator sa scopes all limited <<<"$row"
    tid=01a23dc1-0000-7000-8000-0000000d8ad$n
    sav=NULL
    [ -n "$sa" ] && sav="'$sa'"
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, service_account_id, scopes, all_projects) VALUES ('$tid', '$ws', '$key', $(blob "$d" "${secrets[$key]}"), 'orbit_pat_d8ab', '$creator', $now, $sav, '$scopes', $all);"
    if [ -n "$limited" ]; then
      echo "INSERT INTO api_token_projects (token_id, project_id) VALUES ('$tid', '$limited');"
    fi
    n=$((n + 1))
  done
}

print_vars() {
  local ws=$1 pa=$2 member=$3
  printf -- '--var ws=%s --var pa=%s --var pb=%s --var member=%s' "$ws" "$pa" "$project_b" "$member"
  for key in "${!secrets[@]}"; do printf -- ' --var %s=%s' "$key" "${secrets[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p "$out"
  rm -f "$out/base.sqlite"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $out/base.sqlite"
  q() { sqlite3 "$out/base.sqlite" "$1"; }
  ws=$(q "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  pa=$(q "SELECT id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY created_at LIMIT 1")
  owner=$(q "SELECT user_id FROM memberships WHERE workspace_id = '$ws' AND role = 'owner'")
  member=$(q "SELECT memberships.user_id FROM memberships JOIN users ON users.id = memberships.user_id WHERE workspace_id = '$ws' AND email = 'member@example.com'")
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
  ws=$(q "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  pa=$(q "SELECT id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY created_at LIMIT 1")
  owner=$(q "SELECT user_id FROM memberships WHERE workspace_id = '$ws' AND role = 'owner'")
  member=$(q "SELECT memberships.user_id FROM memberships JOIN users ON users.id = memberships.user_id WHERE workspace_id = '$ws' AND email = 'member@example.com'")
  sql_rows pg "$ws" "$pa" "$owner" "$member" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws" "$pa" "$member"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
