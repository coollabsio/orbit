#!/usr/bin/env bash
# Builds the D6 (chat and the live socket) base databases for the d6-chat-*.json scenarios. The base holds live
# sessions with known tokens; scenarios send them as `Authorization: Bearer ${tok_<user>}`.
#
#   d6-prep.sh sqlite        # /tmp/d6/base.sqlite from data/orbit.sqlite (dev seed)
#   d6-prep.sh pg            # Postgres template go_d6_chat_template (Rust migrate + seed)
#
# Both print the --var flags to pass to replay: the workspace, the member's id, the tokens, the live epoch and
# the newest live event number of the base (seq0). Users: owner (test@example.com, owner), member
# (member@example.com, member), admin (admin6@example.com, admin), guest (guest6@example.com, guest), outsider
# (outsider6@example.com, no membership).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d6_chat_template

declare -A tokens=(
  [owner]=d6-owner-session-token-0000000000000000000000000000000000000000
  [member]=d6-member-session-token-000000000000000000000000000000000000000
  [admin]=d6-admin-session-token-0000000000000000000000000000000000000000
  [guest]=d6-guest-session-token-0000000000000000000000000000000000000000
  [outsider]=d6-outsider-session-token-00000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-00000000d6a1|admin6@example.com|admin"
  [guest]="01a23dc1-0000-7000-8000-00000000d6a2|guest6@example.com|guest"
  [outsider]="01a23dc1-0000-7000-8000-00000000d6a3|outsider6@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships and sessions to add. DIALECT: sqlite or pg.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin guest outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key six', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-00000000d6b$n', '$ws', '$uid', '$role', $now, $now);"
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
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-00000000d6c$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

print_vars() {
  local ws=$1 member=$2 epoch=$3 seq0=$4
  printf -- '--var ws=%s --var member_id=%s --var epoch=%s --var seq0=%s' "$ws" "$member" "$epoch" "$seq0"
  for key in owner member admin guest outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d6
  rm -f /tmp/d6/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d6/base.sqlite"
  ws=$(sqlite3 /tmp/d6/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/d6/base.sqlite
  member=$(sqlite3 /tmp/d6/base.sqlite "SELECT id FROM users WHERE email = 'member@example.com'")
  epoch=$(sqlite3 /tmp/d6/base.sqlite "SELECT generation FROM page_collab_meta WHERE id = 1")
  seq0=$(sqlite3 /tmp/d6/base.sqlite "SELECT COALESCE(MAX(seq), 0) FROM live_events WHERE workspace_id = '$ws'")
  echo "snapshot: /tmp/d6/base.sqlite" >&2
  print_vars "$ws" "$member" "$epoch" "$seq0"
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
  member=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM users WHERE email = 'member@example.com'")
  epoch=$(psql "$pg_root/$tpl" -Atc "SELECT generation FROM page_collab_meta WHERE id = 1")
  seq0=$(psql "$pg_root/$tpl" -Atc "SELECT COALESCE(MAX(seq), 0) FROM live_events WHERE workspace_id = '$ws'")
  echo "pg template: $tpl" >&2
  print_vars "$ws" "$member" "$epoch" "$seq0"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
