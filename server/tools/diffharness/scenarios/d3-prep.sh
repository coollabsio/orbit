#!/usr/bin/env bash
# Builds the D3 (tasks) base databases for the d3-*.json scenarios. Sign-in is not ported to Go yet, so the base
# holds live sessions with known tokens; scenarios send them as `Authorization: Bearer ${tok_<user>}`.
#
#   d3-prep.sh sqlite        # /tmp/d3/base.sqlite from data/orbit.sqlite (dev seed)
#   d3-prep.sh pg            # Postgres template go_d3_template (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com, owner), member
# (member@example.com, member), admin (admin3@example.com, admin), guest (guest3@example.com, guest), outsider
# (outsider3@example.com, no membership).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d3_template

declare -A tokens=(
  [owner]=d3-owner-session-token-0000000000000000000000000000000000000000
  [member]=d3-member-session-token-000000000000000000000000000000000000000
  [admin]=d3-admin-session-token-0000000000000000000000000000000000000000
  [guest]=d3-guest-session-token-0000000000000000000000000000000000000000
  [outsider]=d3-outsider-session-token-00000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-00000000d3a1|admin3@example.com|admin"
  [guest]="01a23dc1-0000-7000-8000-00000000d3a2|guest3@example.com|guest"
  [outsider]="01a23dc1-0000-7000-8000-00000000d3a3|outsider3@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships and sessions to add. DIALECT: sqlite or pg.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin guest outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key three', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-00000000d3b$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  n=0
  for key in owner member admin guest outsider; do
    local hash
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    local blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-00000000d3c$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

print_vars() {
  local ws=$1
  printf -- '--var ws=%s' "$ws"
  for key in owner member admin guest outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d3
  rm -f /tmp/d3/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d3/base.sqlite"
  ws=$(sqlite3 /tmp/d3/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/d3/base.sqlite
  echo "snapshot: /tmp/d3/base.sqlite" >&2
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
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
