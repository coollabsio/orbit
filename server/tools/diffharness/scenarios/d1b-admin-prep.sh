#!/usr/bin/env bash
# Builds the base of d1b-admin.json (the instance admin routes: settings, users, alerts, update, backups).
#
#   d1b-admin-prep.sh sqlite    # /tmp/d1b-admin/base.sqlite from data/orbit.sqlite (dev seed)
#   d1b-admin-prep.sh pg        # Postgres template go_d1b_admin_tpl (Rust migrate + seed)
#
# Both print the --var flags of the base. Replay with ORBIT_UPDATE_CHECK=false (the update check asks the real
# CDN otherwise) and Mailpit running (the dev seed's mail server; the test email and the notices go there):
#
#   ORBIT_UPDATE_CHECK=false diffh replay --snapshot /tmp/d1b-admin/base.sqlite $(d1b-admin-prep.sh sqlite) d1b-admin.json
#
# Users: root (test@example.com, the root user), adm and adm2 (instance admins), mem (no admin), tgt and tgt2
# (plain accounts), sus (suspended), del (deleted), tfa (authenticator app on). Sessions: root, adm, mem. Alerts:
# backup_failed and dns_record_left open, certificate_expiring resolved.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d1b_admin_tpl
p=01a23dc1-0000-7000-8000-000000d1b0

declare -A tokens=(
  [root]=d1b-admin-root-session-token-0000000000000000000000000000000000
  [adm]=d1b-admin-adm-session-token-00000000000000000000000000000000000
  [mem]=d1b-admin-mem-session-token-00000000000000000000000000000000000
)
# key -> id|email|admin|state
declare -A users=(
  [adm]="${p}a1|adm1b@example.com|1|"
  [adm2]="${p}a2|adm21b@example.com|1|"
  [mem]="${p}a3|mem1b@example.com|0|"
  [tgt]="${p}a4|tgt1b@example.com|0|"
  [tgt2]="${p}a5|tgt21b@example.com|0|"
  [sus]="${p}a6|sus1b@example.com|0|suspended"
  [del]="${p}a7|deleted-${p}a7@deleted.invalid|0|deleted"
  [tfa]="${p}a8|tfa1b@example.com|0|"
)

hash_sql() { # hash_sql DIALECT TOKEN
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

blob_sql() { # blob_sql DIALECT HEX
  if [ "$1" = pg ]; then echo "decode('$2', 'hex')"; else echo "X'$2'"; fi
}

sql_rows() { # sql_rows DIALECT
  local dialect=$1 now far=4102444800000 n=0 hour=3600000
  now=$(date +%s%3N)
  for key in adm adm2 mem tgt tgt2 sus del tfa; do
    IFS='|' read -r uid email admin state <<<"${users[$key]}"
    local suspended=NULL deleted=NULL
    [ "$state" = suspended ] && suspended=$now
    [ "$state" = deleted ] && deleted=$now
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, installation_admin, suspended_at, deleted_at, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key one b', '!', $admin, $suspended, $deleted, $((now + n)), $now);"
    n=$((n + 1))
  done
  echo "INSERT INTO user_totp (user_id, secret, enabled_at, created_at) VALUES ('${p}a8', $(blob_sql "$1" 0102030405), $now, $now);"
  echo "INSERT INTO user_recovery_codes (user_id, code_hash, created_at) VALUES ('${p}a8', $(hash_sql "$1" code), $now);"
  n=0
  for key in root adm mem; do
    local email=test@example.com
    [ "$key" != root ] && email=$(cut -d'|' -f2 <<<"${users[$key]}")
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '${p}c$n', $(hash_sql "$dialect" "${tokens[$key]}"), id, $now, $now, $far, $far FROM users WHERE email = '$email';"
    n=$((n + 1))
  done
  echo "DELETE FROM instance_alerts;"
  echo "INSERT INTO instance_alerts (kind, message, link, created_at, updated_at, resolved_at, emailed_at) VALUES ('backup_failed', 'The scheduled backup failed: disk full', '/admin/backups', $((now - 2 * hour)), $((now - hour)), NULL, $((now - 2 * hour)));"
  echo "INSERT INTO instance_alerts (kind, message, link, created_at, updated_at, resolved_at, emailed_at) VALUES ('dns_record_left', 'Orbit could not delete the TXT record.', '/admin/mail/server', $((now - hour)), $((now - hour)), NULL, NULL);"
  echo "INSERT INTO instance_alerts (kind, message, link, created_at, updated_at, resolved_at, emailed_at) VALUES ('certificate_expiring', 'old', '/admin/mail/server', $((now - 3 * hour)), $((now - 3 * hour)), $((now - hour)), NULL);"
}

print_vars() {
  for key in adm adm2 mem tgt tgt2 sus del tfa; do printf -- '--var %s_id=%s ' "$key" "${users[$key]%%|*}"; done
  for key in root adm mem; do printf -- '--var tok_%s=%s ' "$key" "${tokens[$key]}"; done
  printf -- '--var root_id=%s\n' "$1"
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d1b-admin
  base=/tmp/d1b-admin/base.sqlite
  rm -f "$base"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $base"
  sql_rows sqlite | sqlite3 "$base"
  echo "snapshot: $base" >&2
  print_vars "$(sqlite3 "$base" "SELECT root_user_id FROM installation_state")"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  sql_rows pg | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$(psql "$pg_root/$tpl" -Atc "SELECT root_user_id FROM installation_state")"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
