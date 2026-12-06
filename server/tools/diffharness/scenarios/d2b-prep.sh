#!/usr/bin/env bash
# Builds the D2b (custom pages, people import) base databases for the d2b-*.json scenarios. Sign-in is not mounted
# in Go yet, so the base holds live sessions with known tokens; scenarios send them as
# `Authorization: Bearer ${tok_<user>}`.
#
#   d2b-prep.sh sqlite MODE    # /tmp/d2b/base-MODE.sqlite from data/orbit.sqlite (dev seed)
#   d2b-prep.sh pg MODE        # Postgres template go_d2b_tpl_MODE (Rust migrate + seed)
#
# MODE is the saved custom page policy: any, listed (https://grafana.example.com and https://board.example.com)
# or off. Both print the --var flags to pass to replay. Users: owner (test@example.com, owner), member
# (member@example.com, member), admin (admin2b@example.com, admin), guest (guest2b@example.com, guest), outsider
# (outsider2b@example.com, owner of the workspace "Foreign", no membership in the dev workspace). Import people:
# "Ada Lovelace" (linear, ada@example.com) and "Grace Hopper" (asana, no email), each with live tasks. In the
# listed and off modes, the page "old" (https://old.example.com/x) is one the policy does not frame.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
mode=${2:-any}
tpl=go_d2b_tpl_$mode
foreign=01a23dc1-0000-7000-8000-0000002b0f00

declare -A tokens=(
  [owner]=d2b-owner-session-token-000000000000000000000000000000000000000
  [member]=d2b-member-session-token-00000000000000000000000000000000000000
  [admin]=d2b-admin-session-token-000000000000000000000000000000000000000
  [guest]=d2b-guest-session-token-000000000000000000000000000000000000000
  [outsider]=d2b-outsider-session-token-0000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-0000002b00a1|admin2b@example.com|admin"
  [guest]="01a23dc1-0000-7000-8000-0000002b00a2|guest2b@example.com|guest"
  [outsider]="01a23dc1-0000-7000-8000-0000002b00a3|outsider2b@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

# sql_rows DIALECT WORKSPACE: the rows to add. DIALECT: sqlite or pg.
sql_rows() {
  # now is the real time: retention deletes sessions not used for 30 days, so an old one may vanish mid-run.
  local dialect=$1 ws=$2 now far=4102444800000 n=0
  now=$(date +%s%3N)
  for key in admin guest outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key two b', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000002b00b$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  # The outsider owns another workspace.
  local outsider_id=${extra[outsider]%%|*}
  echo "BEGIN;"
  [ "$dialect" = pg ] && echo "SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$foreign', 'Foreign', '01a23dc1-0000-7000-8000-0000002b00bf', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000002b00bf', '$foreign', '$outsider_id', 'owner', $now, $now);"
  echo "COMMIT;"
  n=0
  for key in owner member admin guest outsider; do
    local hash
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    local blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000002b00c$n', $blob, id, $now, $now, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
  # People from imports, with live tasks of the dev workspace.
  echo "INSERT INTO import_people (id, workspace_id, source, name, name_key, email, user_id, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000002b00d1', '$ws', 'linear', 'Ada Lovelace', 'ada lovelace', 'ada@example.com', NULL, $now, $now);"
  echo "INSERT INTO import_people (id, workspace_id, source, name, name_key, email, user_id, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000002b00d2', '$ws', 'asana', 'Grace Hopper', 'grace hopper', NULL, NULL, $now, $now);"
  echo "INSERT INTO import_person_tasks (person_id, task_id) SELECT '01a23dc1-0000-7000-8000-0000002b00d1', id FROM (SELECT id FROM tasks WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY id LIMIT 2) AS picked;"
  echo "INSERT INTO import_person_tasks (person_id, task_id) SELECT '01a23dc1-0000-7000-8000-0000002b00d2', id FROM (SELECT id FROM tasks WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY id DESC LIMIT 1) AS picked;"
  local origins="''"
  if [ "$mode" = listed ]; then
    origins="'https://grafana.example.com' || char(10) || 'https://BOARD.example.com:443/'"
    [ "$dialect" = pg ] && origins="'https://grafana.example.com' || chr(10) || 'https://BOARD.example.com:443/'"
  fi
  # listed and off: a page whose origin the policy does not frame.
  if [ "$mode" != any ]; then
    echo "INSERT INTO custom_pages (id, workspace_id, slug, name, icon, url, admins_only, version, created_by, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000002b00e1', '$ws', 'old', 'Old', NULL, 'https://old.example.com/x', 0, 0, NULL, $now, $now);"
  fi
  echo "UPDATE instance_settings SET custom_page_mode = '$mode', frame_origins = $origins WHERE id = 1;"
}

print_vars() {
  local ws=$1
  printf -- '--var ws=%s --var foreign=%s' "$ws" "$foreign"
  printf -- ' --var ada=01a23dc1-0000-7000-8000-0000002b00d1 --var grace=01a23dc1-0000-7000-8000-0000002b00d2'
  printf -- ' --var admin_id=%s --var outsider_id=%s' "${extra[admin]%%|*}" "${extra[outsider]%%|*}"
  for key in owner member admin guest outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d2b
  base=/tmp/d2b/base-$mode.sqlite
  rm -f "$base"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $base"
  ws=$(sqlite3 "$base" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 "$base"
  echo "snapshot: $base" >&2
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
  echo "usage: $0 sqlite|pg any|listed|off" >&2
  exit 2
  ;;
esac
