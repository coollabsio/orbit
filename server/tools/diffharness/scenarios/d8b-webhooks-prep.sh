#!/usr/bin/env bash
# Builds the base databases of the d8b-webhooks*.json scenarios (outgoing webhooks). The base holds live sessions
# with known tokens; scenarios send them as `Authorization: Bearer ${tok_<user>}`.
#
#   d8b-webhooks-prep.sh sqlite   # /tmp/d8b-wh/base.sqlite from data/orbit.sqlite (dev seed)
#   d8b-webhooks-prep.sh pg       # Postgres template go_d8b_wh_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com), admin (whadmin@example.com),
# member (whmember@example.com), outsider (whoutsider@example.com, owner of the workspace ${other_ws}, which has
# the project ${other_project}).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d8b_wh_tpl
other_ws=01a23dc1-0000-7000-8000-0000000d8b01
other_project=01a23dc1-0000-7000-8000-0000000d8b02

declare -A tokens=(
  [owner]=d8b-wh-owner-session-token-000000000000000000000000000000000000
  [admin]=d8b-wh-admin-session-token-000000000000000000000000000000000000
  [member]=d8b-wh-member-session-token-00000000000000000000000000000000000
  [outsider]=d8b-wh-outsider-session-token-000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-0000000d8ba1|whadmin@example.com|admin"
  [member]="01a23dc1-0000-7000-8000-0000000d8ba2|whmember@example.com|member"
  [outsider]="01a23dc1-0000-7000-8000-0000000d8ba3|whoutsider@example.com|"
)
declare -A emails=([owner]=test@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships, sessions and the outsider's workspace to add.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin member outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key wh', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8bb$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  # The seed's queued jobs (mail.ingest on Postgres) hold worker slots and delay the deliveries on one side.
  echo "DELETE FROM job_attempts WHERE job_id IN (SELECT id FROM jobs WHERE state = 'queued');"
  echo "DELETE FROM jobs WHERE state = 'queued';"
  local outsider_id=${extra[outsider]%%|*}
  [ "$dialect" = pg ] && echo "BEGIN; SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$other_ws', 'Elsewhere', '01a23dc1-0000-7000-8000-0000000d8bb9', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d8bb9', '$other_ws', '$outsider_id', 'owner', $now, $now);"
  [ "$dialect" = pg ] && echo "COMMIT;"
  echo "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) VALUES ('$other_project', '$other_ws', 'Far', 'FAR', '#123456', $now, $now);"
  n=0
  for key in owner admin member outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000d8bc$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

print_vars() {
  printf -- '--var ws=%s --var other_ws=%s --var other_project=%s' "$1" "$other_ws" "$other_project"
  for key in owner admin member outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d8b-wh
  rm -f /tmp/d8b-wh/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d8b-wh/base.sqlite"
  ws=$(sqlite3 /tmp/d8b-wh/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  { echo "PRAGMA foreign_keys = OFF;"; sql_rows sqlite "$ws"; } | sqlite3 /tmp/d8b-wh/base.sqlite
  echo "snapshot: /tmp/d8b-wh/base.sqlite" >&2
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
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
