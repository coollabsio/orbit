#!/usr/bin/env bash
# Builds the base databases of the w5-w5a-*.json scenarios (public webhooks, avatars, TOTP setup, teamspaces). Same as d8b-webhooks-prep.sh plus API tokens. The base holds live sessions
# with known tokens; scenarios send them as `Authorization: Bearer ${tok_<user>}`.
#
#   w5-w5a-prep.sh sqlite   # /tmp/w5a/base.sqlite from data/orbit.sqlite (dev seed)
#   w5-w5a-prep.sh pg       # Postgres template go_w5a_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com), admin (whadmin@example.com),
# member (whmember@example.com), outsider (whoutsider@example.com, owner of the workspace ${other_ws}, which has
# the project ${other_project}).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_w5a_tpl
other_ws=01a23dc1-0000-7000-8000-00000005a001
other_project=01a23dc1-0000-7000-8000-00000005a002

declare -A tokens=(
  [owner]=w5a-owner-session-token-000000000000000000000000000000000000
  [admin]=w5a-admin-session-token-000000000000000000000000000000000000
  [member]=w5a-member-session-token-00000000000000000000000000000000000
  [outsider]=w5a-outsider-session-token-000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-00000005a0a1|whadmin@example.com|admin"
  [member]="01a23dc1-0000-7000-8000-00000005a0a2|whmember@example.com|member"
  [outsider]="01a23dc1-0000-7000-8000-00000005a0a3|whoutsider@example.com|"
)
declare -A emails=([owner]=test@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships, sessions and the outsider's workspace to add.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin member outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key wh', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-00000005a0b$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  # The seed's queued jobs (mail.ingest on Postgres) hold worker slots and delay the deliveries on one side.
  echo "DELETE FROM job_attempts WHERE job_id IN (SELECT id FROM jobs WHERE state = 'queued');"
  echo "DELETE FROM jobs WHERE state = 'queued';"
  local outsider_id=${extra[outsider]%%|*}
  [ "$dialect" = pg ] && echo "BEGIN; SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$other_ws', 'Elsewhere', '01a23dc1-0000-7000-8000-00000005a0b9', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-00000005a0b9', '$other_ws', '$outsider_id', 'owner', $now, $now);"
  [ "$dialect" = pg ] && echo "COMMIT;"
  echo "INSERT INTO projects (id, workspace_id, name, project_key, color, created_at, updated_at) VALUES ('$other_project', '$other_ws', 'Far', 'FAR', '#123456', $now, $now);"
  local bot=01a23dc1-0000-7000-8000-00000005a0a0 spec
  echo "INSERT INTO service_accounts (id, workspace_id, name, created_by, created_at) SELECT '$bot', '$ws', 'Robot', id, $now FROM users WHERE email = 'test@example.com';"
  # name|id|scopes|workspace|creator email|service account
  for spec in "owner|01a23dc1-0000-7000-8000-00000005a0d1|webhooks:manage|$ws|test@example.com|" \
    "admin|01a23dc1-0000-7000-8000-00000005a0d2|webhooks:manage tasks:read|$ws|whadmin@example.com|" \
    "member|01a23dc1-0000-7000-8000-00000005a0d3|webhooks:manage|$ws|whmember@example.com|" \
    "noscope|01a23dc1-0000-7000-8000-00000005a0d4|tasks:read tasks:write|$ws|test@example.com|" \
    "bot|01a23dc1-0000-7000-8000-00000005a0d5|webhooks:manage|$ws|test@example.com|$bot" \
    "outsider|01a23dc1-0000-7000-8000-00000005a0d6|webhooks:manage|$other_ws|whoutsider@example.com|"; do
    IFS='|' read -r name tid scopes tws email acct <<<"$spec"
    local value hash blob acct_sql=NULL
    value=$(printf 'orb_w5a_%s_token_00000000000000000000000000000000' "$name")
    hash=$(printf '%s' "$value" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    [ -n "$acct" ] && acct_sql="'$acct'"
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, service_account_id, scopes, all_projects) SELECT '$tid', '$tws', 'w5a $name', $blob, '${value:0:12}', id, $now, $acct_sql, '$scopes', 1 FROM users WHERE email = '$email';"
  done
  n=0
  for key in owner admin member outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-00000005a0c$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

print_vars() {
  printf -- '--var ws=%s --var other_ws=%s --var other_project=%s' "$1" "$other_ws" "$other_project"
  for key in owner admin member outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  for key in owner admin member noscope bot outsider; do printf -- ' --var api_%s=orb_w5a_%s_token_00000000000000000000000000000000' "$key" "$key"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/w5a
  rm -f /tmp/w5a/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/w5a/base.sqlite"
  ws=$(sqlite3 /tmp/w5a/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  { echo "PRAGMA foreign_keys = OFF;"; sql_rows sqlite "$ws"; } | sqlite3 /tmp/w5a/base.sqlite
  echo "snapshot: /tmp/w5a/base.sqlite" >&2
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
