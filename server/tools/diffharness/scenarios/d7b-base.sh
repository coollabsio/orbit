#!/usr/bin/env bash
# Builds the base database of the d7b-* scenarios (mail transport) from the dev seed: a session of the owner
# (Bearer token d7b-owner-token), two Postmark providers of the seed workspace (Orbit makes their webhook
# credentials), and the seed domain orbit.test routed to the first one. It runs the Rust server on the copy to
# create the providers through the API, so both sides of a replay share the providers' credentials.
#
#   server/tools/diffharness/scenarios/d7b-base.sh /tmp/d7b/base.sqlite
#
# Writes OUT and OUT.vars (the --var flags of the scenarios: ws, pm, pm_other, pm_auth, pm_bad_auth).
# Run the replay with: /tmp/diffh replay --snapshot OUT $(cat OUT.vars) <scenario>
set -euo pipefail
out=${1:?usage: d7b-base.sh OUT.sqlite}
root=$(cd "$(dirname "$0")/../../../.." && pwd)
port=${D7B_BASE_PORT:-24188}
work=$(mktemp -d)
trap 'kill "${pid:-0}" 2>/dev/null || true; rm -rf "$work"' EXIT

rm -f "$out" "$out.vars"
sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $out"
python3 -I - "$out" <<'EOF'
import hashlib, os, sqlite3, sys, time, uuid
db = sqlite3.connect(sys.argv[1])
now = int(time.time() * 1000)
raw = bytearray(now.to_bytes(6, "big") + os.urandom(10))
raw[6] = (raw[6] & 0x0F) | 0x70
raw[8] = (raw[8] & 0x3F) | 0x80
owner = db.execute("SELECT u.id FROM users u JOIN memberships m ON m.user_id = u.id "
                   "WHERE m.role = 'owner' ORDER BY m.created_at LIMIT 1").fetchone()[0]
day = 24 * 60 * 60 * 1000
db.execute("INSERT INTO sessions (id, user_id, token_hash, created_at, last_activity_at, idle_expires_at, "
           "absolute_expires_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
           (str(uuid.UUID(bytes=bytes(raw))), owner, hashlib.sha256(b"d7b-owner-token").digest(), now, now,
            now + 300 * day, now + 300 * day))
db.commit()
EOF

# The Rust server, with the dev server's ORBIT_* environment.
dev_pid=$(ss -ltnpH "sport = :24011" | grep -o 'pid=[0-9]*' | head -1 | cut -d= -f2)
env_args=()
while IFS= read -r -d '' pair; do
  case "$pair" in
    ORBIT_DEV_*|ORBIT_TEST_*|ORBIT_DATABASE_*|ORBIT_PUBLIC_ORIGIN=*|ORBIT_ATTACHMENTS_PATH=*|ORBIT_BACKUPS_PATH=*|ORBIT_PORT=*|ORBIT_BIND=*|ORBIT_METRICS_LISTEN=*) ;;
    ORBIT_*) env_args+=("$pair") ;;
  esac
done < "/proc/$dev_pid/environ"
mkdir -p "$work/attachments" "$work/backups"
env -i PATH="$PATH" HOME="$HOME" "${env_args[@]}" ORBIT_DATABASE_PATH="$out" \
  ORBIT_ATTACHMENTS_PATH="$work/attachments" ORBIT_BACKUPS_PATH="$work/backups" \
  "$root/target/debug/orbit" serve --listen "127.0.0.1:$port" --origin "http://127.0.0.1:$port" >"$work/server.log" 2>&1 &
pid=$!
for _ in $(seq 100); do curl -sf "http://127.0.0.1:$port/health/live" >/dev/null && break; sleep 0.2; done

api() { # api METHOD PATH [JSON] -> body
  curl -sf -X "$1" "http://127.0.0.1:$port$2" -H "authorization: Bearer d7b-owner-token" \
    -H 'content-type: application/json' ${3:+--data "$3"}
}
json() { python3 -I -c 'import json,sys; v=json.load(sys.stdin)
for k in sys.argv[1].split("."): v=v[int(k)] if k.isdigit() else v[k]
print(v)' "$1"; }

ws=$(api GET /api/v1/workspaces | json 0.id)
provider=$(api POST "/api/v1/workspaces/$ws/mail/providers" '{"kind":"postmark","name":"D7b Postmark"}')
pm=$(echo "$provider" | json id)
pm_auth=$(echo "$provider" | python3 -I -c 'import base64,json,sys; s=json.load(sys.stdin)["generated_secrets"]
print(base64.b64encode((s["basic_user"] + ":" + s["basic_password"]).encode()).decode())')
pm_other=$(api POST "/api/v1/workspaces/$ws/mail/providers" '{"kind":"postmark","name":"D7b other"}' | json id)
kill "$pid"; wait "$pid" 2>/dev/null || true
sqlite3 "$out" "UPDATE mail_domains SET provider_id = '$pm' WHERE name = 'orbit.test'"

printf -- '--var %s=%s ' ws "$ws" pm "$pm" pm_other "$pm_other" pm_auth "$pm_auth" \
  pm_bad_auth "$(printf 'nobody:wrong' | base64)" >"$out.vars"
echo "$out: written, with $(wc -w <"$out.vars") var words"
