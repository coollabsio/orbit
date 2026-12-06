#!/usr/bin/env bash
# Builds the base databases of the d8a-content-*.json scenarios (public API: docs, databases, files, trash,
# comments, teamspaces, activity, mail). The base is the dev seed plus API tokens with known values; scenarios send them
# as `Authorization: Bearer ${tok_<name>}`.
#
#   d8a-content-prep.sh sqlite   # /tmp/d8a-content/base.sqlite from data/orbit.sqlite (dev seed)
#   d8a-content-prep.sh pg       # Postgres template go_d8a_a_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Tokens (owner test@example.com unless noted):
#   full     every task and docs scope, all projects
#   granted  tasks:read tasks:write docs:read docs:write, only the seed project
#   tread    tasks:read            dread   docs:read          twrite  tasks:write
#   bot      service account "Robot", tasks:read tasks:write docs:read docs:write, all projects
#   member   member@example.com, tasks:read tasks:write docs:read docs:write, all projects
#   mail     mail:read mail:write  mread   mail:read
#   mbot     service account "Robot", mail:read mail:write
#   mmember  member@example.com, mail:read mail:write
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d8a_a_tpl
now=1764800000000
bot_account=01a23dc1-0000-7000-8000-0000000d8aa0

# name|token id|scopes|all_projects|service account|creator email
tokens=(
  "full|01a23dc1-0000-7000-8000-0000000d8aa1|tasks:read tasks:write docs:read docs:write|1||test@example.com"
  "granted|01a23dc1-0000-7000-8000-0000000d8aa2|tasks:read tasks:write docs:read docs:write|0||test@example.com"
  "tread|01a23dc1-0000-7000-8000-0000000d8aa3|tasks:read|1||test@example.com"
  "dread|01a23dc1-0000-7000-8000-0000000d8aa4|docs:read|0||test@example.com"
  "twrite|01a23dc1-0000-7000-8000-0000000d8aa5|tasks:write|1||test@example.com"
  "bot|01a23dc1-0000-7000-8000-0000000d8aa6|tasks:read tasks:write docs:read docs:write|1|$bot_account|test@example.com"
  "member|01a23dc1-0000-7000-8000-0000000d8aa7|tasks:read tasks:write docs:read docs:write|1||member@example.com"
  "mail|01a23dc1-0000-7000-8000-0000000d8aa8|mail:read mail:write|1||test@example.com"
  "mread|01a23dc1-0000-7000-8000-0000000d8aa9|mail:read|1||test@example.com"
  "mbot|01a23dc1-0000-7000-8000-0000000d8aaa|mail:read mail:write|1|$bot_account|test@example.com"
  "mmember|01a23dc1-0000-7000-8000-0000000d8aab|mail:read mail:write|1||member@example.com"
)

token_value() { printf 'orb_d8aa_%s_token_00000000000000000000000000000000' "$1"; }

sql_rows() {
  local dialect=$1 ws=$2
  echo "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) SELECT '$bot_account', '$ws', 'Robot', id, $now FROM users WHERE email = 'test@example.com';"
  for row in "${tokens[@]}"; do
    IFS='|' read -r name tid scopes all account email <<<"$row"
    local value hash blob account_sql=NULL
    value=$(token_value "$name")
    hash=$(printf '%s' "$value" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    [ -n "$account" ] && account_sql="'$account'"
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, service_account_id, scopes, all_projects) SELECT '$tid', '$ws', 'd8a $name', $blob, '${value:0:12}', id, $now, $account_sql, '$scopes', $all FROM users WHERE email = '$email';"
    if [ "$all" = 0 ]; then
      echo "INSERT INTO api_token_projects (token_id, project_id) SELECT '$tid', id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL;"
    fi
  done
}

print_vars() {
  printf -- '--var ws=%s --var sched=%s' "$1" "$(date -u -d '+30 days' +%Y-%m-%dT09:00:00Z)"
  for row in "${tokens[@]}"; do
    local name=${row%%|*}
    printf -- ' --var tok_%s=%s' "$name" "$(token_value "$name")"
  done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d8a-content
  rm -f /tmp/d8a-content/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d8a-content/base.sqlite"
  ws=$(sqlite3 /tmp/d8a-content/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/d8a-content/base.sqlite
  echo "snapshot: /tmp/d8a-content/base.sqlite" >&2
  print_vars "$ws"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws"
  ;;
drop)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl"
  ;;
*)
  echo "usage: $0 sqlite|pg|drop" >&2
  exit 2
  ;;
esac
