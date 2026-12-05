#!/usr/bin/env bash
# Builds the D6 push base databases and the APNs/FCM credentials for the d6-push*.json scenarios.
#
#   d6-push-prep.sh sqlite   # /tmp/d6push/base.sqlite from data/orbit.sqlite (dev seed)
#   d6-push-prep.sh pg       # Postgres template go_d6_push_template (Rust migrate + seed)
#   d6-push-prep.sh env      # prints the ORBIT_APNS_* and ORBIT_FCM_* exports of throwaway test keys
#
# The base gets live sessions with known tokens (owner test@example.com, member member@example.com), a fixed
# VAPID key (so both servers answer the same /push/key), and no unpushed notifications (so the inbox loop never
# reaches a real push service). Both database modes print the --var flags for replay.
#
# d6-push.json needs the `env` exports (APNs and FCM configured); d6-push-off.json runs without them.
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d6_push_template
work=/tmp/d6push
# The sender key of RFC 8291 appendix A: a valid P-256 scalar, as push_keys stores it (32 raw bytes).
vapid=c9f58f89813e9f8e872e71f42aa64e1757c9254dcc62b72ddc010bb4043ea11c

declare -A tokens=(
  [owner]=d6push-owner-session-token-000000000000000000000000000000000000
  [member]=d6push-member-session-token-0000000000000000000000000000000000
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

# sql_rows DIALECT: the sessions, the VAPID key and the inbox reset. DIALECT: sqlite or pg.
sql_rows() {
  local dialect=$1 now=1764800000000 far=4102444800000 n=0 key="X'$vapid'"
  [ "$dialect" = pg ] && key="decode('$vapid', 'hex')"
  for who in owner member; do
    local hash blob
    hash=$(printf '%s' "${tokens[$who]}" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000d6e0$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$who]}';"
    n=$((n + 1))
  done
  echo "DELETE FROM push_keys;"
  echo "INSERT INTO push_keys (id, private_key, created_at) VALUES (1, $key, $now);"
  echo "UPDATE notifications SET pushed_at = $now WHERE pushed_at IS NULL;"
}

print_vars() {
  printf -- '--var member_id=%s' "$1"
  for who in owner member; do printf -- ' --var tok_%s=%s' "$who" "${tokens[$who]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p "$work"
  rm -f "$work/base.sqlite"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $work/base.sqlite"
  sql_rows sqlite | sqlite3 "$work/base.sqlite"
  echo "snapshot: $work/base.sqlite" >&2
  print_vars "$(sqlite3 "$work/base.sqlite" "SELECT id FROM users WHERE email = 'member@example.com'")"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  sql_rows pg | psql "$pg_root/$tpl" -q >&2
  echo "pg template: $tpl" >&2
  print_vars "$(psql "$pg_root/$tpl" -Atc "SELECT id FROM users WHERE email = 'member@example.com'")"
  ;;
env)
  mkdir -p "$work"
  [ -f "$work/apns.p8" ] || openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$work/apns.p8" 2>/dev/null
  if [ ! -f "$work/fcm.json" ]; then
    openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -out "$work/fcm.pem" 2>/dev/null
    python3 -c 'import json,sys; print(json.dumps({"type": "service_account", "project_id": "orbit-diffh", "client_email": "push@orbit-diffh.iam.gserviceaccount.com", "private_key": open(sys.argv[1]).read()}))' "$work/fcm.pem" >"$work/fcm.json"
  fi
  echo "export ORBIT_APNS_KEY_FILE=$work/apns.p8 ORBIT_APNS_KEY_ID=KEY1234567 ORBIT_APNS_TEAM_ID=TEAM123456 ORBIT_FCM_SERVICE_ACCOUNT_FILE=$work/fcm.json"
  ;;
*)
  echo "usage: $0 sqlite|pg|env" >&2
  exit 2
  ;;
esac
