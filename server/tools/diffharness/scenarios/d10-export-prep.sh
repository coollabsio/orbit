#!/usr/bin/env bash
# Builds the D10 workspace export base for d10-export-compare.py. The base holds live sessions with known tokens
# (sent as `Authorization: Bearer <token>`).
#
#   d10-export-prep.sh sqlite   # /tmp/d10w/base.sqlite from data/orbit.sqlite (dev seed)
#   d10-export-prep.sh pg       # Postgres template go_d10_w_exp_tpl (Rust migrate + seed)
#
# Both write /tmp/d10w/vars: ws, member_id, admin_id and tok_<user>. Users: owner (test@example.com), member
# (member@example.com), admin (admin10@example.com), outsider (outsider10@example.com, no membership).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d10_w_exp_tpl
mkdir -p /tmp/d10w

declare -A tokens=(
  [owner]=d10-owner-session-token-000000000000000000000000000000000000000
  [member]=d10-member-session-token-00000000000000000000000000000000000000
  [admin]=d10-admin-session-token-000000000000000000000000000000000000000
  [outsider]=d10-outsider-session-token-0000000000000000000000000000000000
)
declare -A emails=([owner]=test@example.com [member]=member@example.com [admin]=admin10@example.com
  [outsider]=outsider10@example.com)
admin_id=01a23dc1-0000-7000-8000-0000000d10a1
outsider_id=01a23dc1-0000-7000-8000-0000000d10a2

sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$admin_id', 'admin10@example.com', 'admin10@example.com', 'Ada Admin', '!', $now, $now);"
  echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$outsider_id', 'outsider10@example.com', 'outsider10@example.com', 'Otto Outsider', '!', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d10b1', '$ws', '$admin_id', 'admin', $now, $now);"
  for key in owner member admin outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000d10c$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

write_vars() {
  local ws=$1 member=$2
  {
    printf -- '--var ws=%s --var member_id=%s --var admin_id=%s' "$ws" "$member" "$admin_id"
    for key in owner member admin outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
    echo
  } >/tmp/d10w/vars
  cat /tmp/d10w/vars
}

case "${1:-}" in
sqlite)
  rm -f /tmp/d10w/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d10w/base.sqlite"
  ws=$(sqlite3 /tmp/d10w/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/d10w/base.sqlite
  write_vars "$ws" "$(sqlite3 /tmp/d10w/base.sqlite "SELECT id FROM users WHERE email = 'member@example.com'")"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" nice "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" nice "$root/target/debug/orbit" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  write_vars "$ws" "$(psql "$pg_root/$tpl" -Atc "SELECT id FROM users WHERE email = 'member@example.com'")"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
