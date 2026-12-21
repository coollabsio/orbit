#!/usr/bin/env bash
# Builds the base databases, the environment and the two server wrappers for the calls-*.json scenarios.
#
#   calls-prep.sh env             # prints the exports: a fixed throwaway ORBIT_APP_KEY and the call variables
#   calls-prep.sh bins RUST GO    # wrappers that give each side its own SFU, TURN and relay ports
#   calls-prep.sh sqlite          # $work/base.sqlite: Rust migrate + seed, then the rows below
#   calls-prep.sh pg              # Postgres template go_calls_tpl: the same
#
# Both servers run their SFU and TURN server on the same host, so a shared ORBIT_CALLS_SFU_PORT would collide: the
# wrappers set the ports of each side (A: SFU 24311, TURN 24312, relays 24320-24329; B: 24313, 24314, 24330-24339).
# calls-config.json hides these ports in the admin settings, and the scenario moves TURN to an external URL before
# the first join, so both sides hand out the same ICE servers.
#
# Users: owner (test@example.com, owner, installation admin), member (member@example.com, in a DM with the owner),
# carol (carol@example.com, member), outsider (outsider@example.com, no membership). Both database modes print the
# --var flags for replay. The seed runs with the app key of `env`, so run `eval "$(calls-prep.sh env)"` first.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_calls_tpl
work=${CALLS_DIFFH_DIR:-$HOME/.cache/orbit-diffh-calls}
rust=${CALLS_DIFFH_RUST:-$root/target/debug/orbit}
# Without a psql on the host, the one in the dev Postgres container (CALLS_DIFFH_PG_CONTAINER).
if ! command -v psql >/dev/null; then
  psql() {
    local url=${1/127.0.0.1:15432/127.0.0.1:5432}
    shift
    docker exec -i "${CALLS_DIFFH_PG_CONTAINER:-orbit-dev-pg}" psql "$url" "$@"
  }
fi

declare -A tokens=(
  [owner]=calls-owner-session-token-00000000000000000000000000000000000
  [member]=calls-member-session-token-0000000000000000000000000000000000
  [carol]=calls-carol-session-token-00000000000000000000000000000000000
  [outsider]=calls-outsider-session-token-000000000000000000000000000000
)
declare -A extra=(
  [carol]="01a23dc1-0000-7000-8000-0000000ca001|carol@example.com|member"
  [outsider]="01a23dc1-0000-7000-8000-0000000ca002|outsider@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com [carol]=carol@example.com
  [outsider]=outsider@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships and sessions to add. DIALECT: sqlite or pg.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in carol outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000ca10$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    n=$((n + 1))
  done
  n=0
  for key in owner member carol outsider; do
    local hash blob
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000ca20$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
}

# print_vars QUERY: QUERY runs one SQL statement on the base and prints its value.
print_vars() {
  local query=$1 ws
  ws=$($query "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  printf -- '--var ws=%s' "$ws"
  printf -- ' --var general=%s' "$($query "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND is_default = 1")"
  printf -- ' --var leadership=%s' "$($query "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND name = 'leadership'")"
  printf -- ' --var dm=%s' "$($query "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND kind = 'dm'")"
  for key in owner member carol outsider; do
    printf -- ' --var %s_id=%s' "$key" "$($query "SELECT id FROM users WHERE email = '${emails[$key]}'")"
    printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"
  done
  echo
}

app_key() {
  mkdir -p "$work"
  [ -f "$work/app.key" ] || head -c 32 /dev/urandom | base64 >"$work/app.key"
  cat "$work/app.key"
}

case "${1:-}" in
env)
  echo "export ORBIT_ENV=development ORBIT_APP_KEY=$(app_key) ORBIT_CALLS_PUBLIC_IP=127.0.0.1 ORBIT_CALLS_TURN_ALLOW_PRIVATE=true"
  ;;
bins)
  [ $# -eq 3 ] || { echo "usage: $0 bins RUST GO" >&2; exit 2; }
  mkdir -p "$work"
  write() { # NAME BIN SFU TURN RELAYS
    printf '#!/bin/sh\nexport ORBIT_CALLS_SFU_PORT=%s ORBIT_CALLS_TURN_PORT=%s ORBIT_CALLS_TURN_RELAY_PORTS=%s\nexec %s "$@"\n' \
      "$3" "$4" "$5" "$(realpath "$2")" >"$work/$1"
    chmod +x "$work/$1"
    echo "$work/$1" >&2
  }
  write rust-orbit "$2" 24311 24312 24320-24329
  write go-orbit "$3" 24313 24314 24330-24339
  printf -- '--a-bin %s --b-bin %s\n' "$work/rust-orbit" "$work/go-orbit"
  ;;
sqlite)
  : "${ORBIT_APP_KEY:?run eval \"\$($0 env)\" first}"
  mkdir -p "$work"
  rm -f "$work/base.sqlite"
  ORBIT_ENV=development ORBIT_DATABASE_PATH="$work/base.sqlite" "$rust" migrate run >&2
  ORBIT_ENV=development ORBIT_DATABASE_PATH="$work/base.sqlite" "$rust" seed >&2
  ws=$(sqlite3 "$work/base.sqlite" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 "$work/base.sqlite"
  echo "snapshot: $work/base.sqlite" >&2
  print_vars "sqlite3 $work/base.sqlite"
  ;;
pg)
  : "${ORBIT_APP_KEY:?run eval \"\$($0 env)\" first}"
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$rust" migrate run >&2
  ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$rust" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q >&2
  echo "pg template: $tpl" >&2
  print_vars "psql $pg_root/$tpl -Atc"
  ;;
*)
  echo "usage: $0 env|bins RUST GO|sqlite|pg" >&2
  exit 2
  ;;
esac
