#!/usr/bin/env bash
# Builds the D5 (docs databases) base for the d5-*.json scenarios. Sign-in and page creation may not be ported
# to Go yet, so the base holds live sessions with known tokens (send `Authorization: Bearer ${tok_<user>}`) and
# database pages made by the Rust server: db_a and db_b (empty databases as POST /pages kind=database makes
# them), db_private (the owner's private database), and host (a plain page that can hold a linked view).
#
#   d5-prep.sh sqlite        # /tmp/d5/base.sqlite from data/orbit.sqlite (dev seed)
#   d5-prep.sh pg            # Postgres template go_d5_template (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com, owner), member
# (member@example.com, member), guest (guest5@example.com, guest), outsider (outsider5@example.com).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d5_template
port=24159

declare -A tokens=(
  [owner]=d5-owner-session-token-0000000000000000000000000000000000000000
  [member]=d5-member-session-token-000000000000000000000000000000000000000
  [guest]=d5-guest-session-token-0000000000000000000000000000000000000000
  [outsider]=d5-outsider-session-token-00000000000000000000000000000000000
)
declare -A extra=(
  [guest]="01a23dc1-0000-7000-8000-00000000d5a2|guest5@example.com|guest"
  [outsider]="01a23dc1-0000-7000-8000-00000000d5a3|outsider5@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in guest outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key five', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-00000000d5b$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  n=0
  # last_activity_at is far ahead: workspace retention deletes sessions idle for 30 days, and make_pages starts a
  # server that may run it before the pages are made.
  for key in owner member guest outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-00000000d5c$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

app_key() {
  local pid
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p'
}

# make_pages ENV...: starts Rust on the base, creates the pages, stops it; prints the page vars.
make_pages() {
  local ws=$1 dir
  shift
  dir=$(mktemp -d)
  env "$@" ORBIT_ENV=development ORBIT_APP_KEY="$(app_key)" ORBIT_ATTACHMENTS_PATH="$dir/att" \
    ORBIT_BACKUPS_PATH="$dir/bak" "$root/target/debug/orbit" serve --listen 127.0.0.1:$port \
    --origin http://127.0.0.1:$port >"$dir/server.log" 2>&1 &
  local server=$!
  for _ in $(seq 100); do curl -sf -o /dev/null http://127.0.0.1:$port/health/ready && break; sleep 0.2; done
  local auth="Authorization: Bearer ${tokens[owner]}" url=http://127.0.0.1:$port/api/v1/workspaces/$ws/pages
  page() { curl -sf -H "$auth" -H 'Content-Type: application/json' -d "$1" "$url" | sed -n 's/^{"id":"\([^"]*\)".*/\1/p'; }
  local db_a db_b db_private host
  db_a=$(page '{"kind":"database","title":"Tasks DB"}')
  db_b=$(page '{"kind":"database","title":"Projects DB"}')
  db_private=$(page '{"kind":"database","title":"Private DB","private":true}')
  host=$(page '{"kind":"page","title":"Host page"}')
  kill "$server"
  wait "$server" 2>/dev/null || true
  [ -n "$db_a" ] && [ -n "$db_b" ] && [ -n "$db_private" ] && [ -n "$host" ] || {
    cat "$dir/server.log" >&2
    echo "page creation failed" >&2
    exit 2
  }
  printf -- ' --var db_a=%s --var db_b=%s --var db_private=%s --var host=%s' "$db_a" "$db_b" "$db_private" "$host"
}

# print_vars WS QUERY: QUERY runs one SQL statement and prints its single value.
print_vars() {
  local ws=$1 query=$2
  printf -- '--var ws=%s' "$ws"
  for key in owner member guest outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  for key in owner member guest; do
    local email=${emails[$key]:-${extra[$key]#*|}}
    email=${email%%|*}
    printf -- ' --var m_%s=%s' "$key" "$($query "SELECT id FROM users WHERE email = '$email'")"
  done
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d5
  rm -f /tmp/d5/base.sqlite*
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/d5/base.sqlite"
  ws=$(sqlite3 /tmp/d5/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/d5/base.sqlite
  vars=$(print_vars "$ws" "sqlite3 /tmp/d5/base.sqlite")$(make_pages "$ws" ORBIT_DATABASE_PATH=/tmp/d5/base.sqlite)
  sqlite3 /tmp/d5/base.sqlite "PRAGMA wal_checkpoint(TRUNCATE)" >/dev/null
  echo "snapshot: /tmp/d5/base.sqlite" >&2
  echo "$vars"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  key=$(app_key)
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q >&2
  vars=$(print_vars "$ws" "psql $pg_root/$tpl -Atc")$(make_pages "$ws" ORBIT_DATABASE_URL="$pg_root/$tpl")
  echo "pg template: $tpl" >&2
  echo "$vars"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
