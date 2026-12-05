#!/usr/bin/env bash
# Builds the base database of the d2-*.json scenarios (workspace routes: workspaces, members, roles, project grants,
# invitations, audit). The base holds live sessions with known tokens; scenarios send them as
# `Authorization: Bearer ${tok_<user>}`.
#
#   d2-prep.sh sqlite        # /tmp/d2/base.sqlite from data/orbit.sqlite (dev seed)
#   d2-prep.sh pg            # Postgres template go_d2_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com, owner, installation admin), member
# (member@example.com, member), admin (admin2d@, admin), guest (guest2d@, guest), member2 (member2d@, member, the
# target of role changes and removal), outsider (outsider2d@, owner of the workspace "Foreign", no membership in the
# dev workspace) and joiner (joiner2d@, no workspace). Invitations of the dev workspace with known tokens: inv_joiner
# (joiner2d@), inv_newbie (newbie2d@, no account), inv_mismatch (other2d@), inv_expired (late2d@, expired),
# inv_revoked (gone2d@, revoked).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d2_tpl
foreign=01a23dc1-0000-7000-8000-0000002d0f00
p=01a23dc1-0000-7000-8000-0000002d

declare -A tokens=(
  [owner]=d2-owner-session-token-0000000000000000000000000000000000000000
  [member]=d2-member-session-token-000000000000000000000000000000000000000
  [admin]=d2-admin-session-token-0000000000000000000000000000000000000000
  [guest]=d2-guest-session-token-0000000000000000000000000000000000000000
  [member2]=d2-member2-session-token-00000000000000000000000000000000000000
  [outsider]=d2-outsider-session-token-000000000000000000000000000000000000
  [joiner]=d2-joiner-session-token-000000000000000000000000000000000000000
)
# key -> id|email|role in the dev workspace ("" for none)
declare -A extra=(
  [admin]="${p}00a1|admin2d@example.com|admin"
  [guest]="${p}00a2|guest2d@example.com|guest"
  [outsider]="${p}00a3|outsider2d@example.com|"
  [joiner]="${p}00a4|joiner2d@example.com|"
  [member2]="${p}00a5|member2d@example.com|member"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)
# invitation key -> id|email|state
declare -A invitations=(
  [joiner]="${p}00f1|Joiner2d@Example.com|pending"
  [newbie]="${p}00f2|newbie2d@example.com|pending"
  [mismatch]="${p}00f3|other2d@example.com|pending"
  [expired]="${p}00f4|late2d@example.com|expired"
  [revoked]="${p}00f5|gone2d@example.com|revoked"
)

hash_sql() { # hash_sql DIALECT TOKEN
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

# sql_rows DIALECT WORKSPACE: the rows to add. DIALECT: sqlite or pg.
sql_rows() {
  # now is the real time: retention deletes sessions not used for 30 days, so an old one may vanish mid-run.
  local dialect=$1 ws=$2 now far=4102444800000 n=0 day=86400000
  now=$(date +%s%3N)
  for key in admin guest outsider joiner member2; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key two d', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}00b$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  local outsider_id=${extra[outsider]%%|*}
  echo "BEGIN;"
  [ "$dialect" = pg ] && echo "SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$foreign', 'Foreign', '${p}00bf', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}00bf', '$foreign', '$outsider_id', 'owner', $now, $now);"
  echo "COMMIT;"
  n=0
  for key in owner member admin guest member2 outsider joiner; do
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '${p}00c$n', $(hash_sql "$dialect" "${tokens[$key]}"), id, $now, $now, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
  for key in joiner newbie mismatch expired revoked; do
    IFS='|' read -r iid email state <<<"${invitations[$key]}"
    local expires=$((now + 7 * day)) revoked=NULL created=$now
    [ "$state" = expired ] && expires=$((now - day)) && created=$((now - 8 * day))
    [ "$state" = revoked ] && revoked=$now
    local lower=${email,,}
    echo "INSERT INTO workspace_invitations (id, workspace_id, email, normalized_email, role, delivery, token_hash, invited_by, expires_at, revoked_at, created_at) SELECT '$iid', '$ws', '$email', '$lower', 'member', 'manual', $(hash_sql "$dialect" "d2-invitation-$key-token"), id, $expires, $revoked, $created FROM users WHERE email = 'test@example.com';"
  done
}

print_vars() { # print_vars QUERY_CMD
  local q=$1 ws project channel
  ws=$($q "SELECT id FROM workspaces WHERE id <> '$foreign' ORDER BY created_at LIMIT 1")
  project=$($q "SELECT id FROM projects WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY created_at, id LIMIT 1")
  channel=$($q "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND kind = 'private' ORDER BY created_at LIMIT 1")
  printf -- '--var ws=%s --var foreign=%s --var project=%s --var channel=%s' "$ws" "$foreign" "$project" "$channel"
  printf -- ' --var owner_id=%s --var member_id=%s' "$($q "SELECT id FROM users WHERE email = 'test@example.com'")" \
    "$($q "SELECT id FROM users WHERE email = 'member@example.com'")"
  printf -- ' --var owner_m=%s --var member_m=%s' \
    "$($q "SELECT m.id FROM memberships m JOIN users u ON u.id = m.user_id WHERE u.email = 'test@example.com' AND m.workspace_id = '$ws'")" \
    "$($q "SELECT m.id FROM memberships m JOIN users u ON u.id = m.user_id WHERE u.email = 'member@example.com' AND m.workspace_id = '$ws'")"
  local n=0
  for key in admin guest outsider joiner member2; do
    printf -- ' --var %s_id=%s' "$key" "${extra[$key]%%|*}"
    [ -n "$(cut -d'|' -f3 <<<"${extra[$key]}")" ] && printf -- ' --var %s_m=%s' "$key" "${p}00b$n"
    n=$((n + 1))
  done
  printf -- ' --var outsider_m=%s' "${p}00bf"
  for key in owner member admin guest member2 outsider joiner; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  for key in joiner newbie mismatch expired revoked; do
    printf -- ' --var inv_%s=d2-invitation-%s-token --var inv_%s_id=%s' "$key" "$key" "$key" "${invitations[$key]%%|*}"
  done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d2
  base=/tmp/d2/base.sqlite
  rm -f "$base"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $base"
  ws=$(sqlite3 "$base" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 "$base"
  echo "snapshot: $base" >&2
  print_vars "sqlite3 $base"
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
  print_vars "psql $pg_root/$tpl -Atc"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
