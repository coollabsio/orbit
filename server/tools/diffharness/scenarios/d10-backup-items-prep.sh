#!/usr/bin/env bash
# Builds the base of d10-backup-items.json (instance admins browse a backup and copy one page or task back). The Rust
# server writes the items (d10-backup-items-seed.py), the Rust CLI makes an encrypted backup, then the items change:
# a page and a database row are purged, a property, a label, a member and a project go away.
#
#   d10-backup-items-prep.sh sqlite   # /tmp/d10bi/base.sqlite, /tmp/d10bi/attachments, /tmp/d10bi/backups
#   d10-backup-items-prep.sh pg       # Postgres template go_d10_w_bi_tpl, /tmp/d10bi-pg/{attachments,backups}
#
# Both print the replay flags (--snapshot or --pg-template, --attachments, --backups, --var). The Rust server runs on
# 127.0.0.1:24256 while the script works. Users: owner (test@example.com, installation admin), admin
# (bi-admin@example.com, workspace admin only), member (bi-member@example.com, leaves after the backup).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
here=$(cd "$(dirname "$0")" && pwd)
rust=$root/target/debug/orbit
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d10_w_bi_tpl
port=24256
now=1764800000000
far=4102444800000
tok_owner=d10bi-owner-session-token-000000000000000000000000000000000000
tok_admin=d10bi-admin-session-token-000000000000000000000000000000000000
admin_id=01a23dc1-0000-7000-8000-0000000d10a1
member_id=01a23dc1-0000-7000-8000-0000000d10a2
new_bug=01a23dc1-0000-7000-8000-0000000d10b1

mode=${1:-}
case "$mode" in
sqlite) dir=/tmp/d10bi ;;
pg) dir=/tmp/d10bi-pg ;;
*) echo "usage: $0 sqlite|pg" >&2; exit 2 ;;
esac

pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
export ORBIT_APP_KEY ORBIT_ENV
ORBIT_APP_KEY=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
ORBIT_ENV=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_ENV=//p')

rm -rf "$dir"
mkdir -p "$dir/attachments" "$dir/backups"
if [ "$mode" = sqlite ]; then
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $dir/base.sqlite"
  cp -a "$root/data/attachments/." "$dir/attachments/"
  store=(--database "$dir/base.sqlite")
  sql() { sqlite3 "$dir/base.sqlite" "$@"; }
  blob() { echo "X'$1'"; }
else
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl WITH (FORCE)" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  export ORBIT_DATABASE_URL=$pg_root/$tpl
  store=()
  "$rust" --attachments "$dir/attachments" --backups "$dir/backups" migrate run >&2
  "$rust" --attachments "$dir/attachments" --backups "$dir/backups" seed >&2
  sql() { psql "$ORBIT_DATABASE_URL" -qAt -c "$1"; }
  blob() { echo "decode('$1', 'hex')"; }
fi
orbit() { "$rust" "${store[@]}" --attachments "$dir/attachments" --backups "$dir/backups" "$@"; }

ws=$(sql "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
project=$(sql "SELECT id FROM projects WHERE workspace_id = '$ws' AND project_key = 'GEN'")
for user in "$admin_id|bi-admin@example.com|admin|1" "$member_id|bi-member@example.com|member|2"; do
  IFS='|' read -r uid email role n <<<"$user"
  sql "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$email', '!', $now, $now)"
  sql "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-0000000d10c$n', '$ws', '$uid', '$role', $now, $now)"
done
# A second workspace, trashed after the backup. Its lowercase name sorts first only when case is ignored.
side_ws=01a23dc1-0000-7000-8000-0000000d10e1
sql "BEGIN; INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('$side_ws', 'alpha side', '01a23dc1-0000-7000-8000-0000000d10e2', $now, $now); INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) SELECT '01a23dc1-0000-7000-8000-0000000d10e2', '$side_ws', id, 'owner', $now, $now FROM users WHERE email = 'test@example.com'; COMMIT;"
n=0
for pair in "test@example.com|$tok_owner" "bi-admin@example.com|$tok_admin"; do
  IFS='|' read -r email token <<<"$pair"
  hash=$(printf '%s' "$token" | sha256sum | cut -d' ' -f1)
  sql "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-0000000d10d$n', $(blob "$hash"), id, $now, $far, $far, $far FROM users WHERE email = '$email'"
  n=$((n + 1))
done

serve() {
  "$rust" "${store[@]}" --attachments "$dir/attachments" --backups "$dir/backups" serve --listen "127.0.0.1:$port" \
    --origin "http://127.0.0.1:$port" >>"$dir/rust.log" 2>&1 &
  server=$!
  for _ in $(seq 1 300); do
    curl -fs "http://127.0.0.1:$port/health/live" >/dev/null 2>&1 && return
    sleep 0.2
  done
  echo "the Rust server did not start; see $dir/rust.log" >&2
  exit 1
}
stop() { kill "$server"; wait "$server" 2>/dev/null || true; server=; }
server=
trap '[ -n "$server" ] && kill "$server" 2>/dev/null' EXIT

serve
python3 "$here/d10-backup-items-seed.py" before "http://127.0.0.1:$port" "$tok_owner" "$ws" "$member_id" "$project" \
  >"$dir/items.vars"
stop
orbit backup create >&2
backup=$(ls -t "$dir/backups/snapshots" | head -1)
# A copy of the backup with one byte more in its first file: verification fails (422 backup_unreadable).
broken=01a23dc1-0000-7000-8000-0000000d10f1
cp -a "$dir/backups/snapshots/$backup" "$dir/backups/snapshots/$broken"
python3 - "$dir/backups/snapshots/$broken" "$broken" <<'PY'
import json, sys
manifest_path = sys.argv[1] + "/manifest.json"
manifest = json.load(open(manifest_path))
manifest["id"] = sys.argv[2]
json.dump(manifest, open(manifest_path, "w"))
with open(sys.argv[1] + "/" + manifest["files"][0]["path"], "ab") as damaged:
    damaged.write(b"x")
PY
# shellcheck disable=SC1091
. "$dir/items.vars"
gone_blob=$(sql "SELECT blob_id FROM page_files WHERE page_id = '$bi_gone'")
gone_key=$(sql "SELECT storage_key FROM attachment_blobs WHERE id = '$gone_blob'")

serve
python3 "$here/d10-backup-items-seed.py" after "http://127.0.0.1:$port" "$tok_owner" "$ws" "$dir/items.vars"
stop
# The purged page's blob is gone from the live store too: its bytes are only in the snapshot.
sql "DELETE FROM attachment_blobs WHERE id = '$gone_blob'"
rm -f "$dir/attachments/$gone_key"
# The member leaves; the label is recreated with a new id and another case; the temporary project is deleted.
sql "DELETE FROM task_assignees WHERE user_id = '$member_id'"
sql "DELETE FROM memberships WHERE user_id = '$member_id'"
sql "DELETE FROM task_labels WHERE label_id = '$bi_bug'"
sql "DELETE FROM labels WHERE id = '$bi_bug'"
sql "INSERT INTO labels (id, workspace_id, project_id, name, color, created_at, updated_at) VALUES ('$new_bug', '$ws', '$bi_project', 'BI-Bug', '#ff0000', $now, $now)"
sql "UPDATE projects SET deleted_at = $now WHERE id = '$bi_temp'"
sql "UPDATE workspaces SET deleted_at = $now WHERE id = '$side_ws'"

if [ "$mode" = sqlite ]; then
  printf -- '--snapshot %s ' "$dir/base.sqlite"
else
  printf -- '--pg-template %s ' "$tpl"
fi
printf -- '--attachments %s --backups %s --var ws=%s --var side_ws=%s --var backup=%s --var broken=%s --var tok_owner=%s --var tok_admin=%s' \
  "$dir/attachments" "$dir/backups" "$ws" "$side_ws" "$backup" "$broken" "$tok_owner" "$tok_admin"
while IFS='=' read -r key value; do printf -- ' --var %s=%s' "$key" "$value"; done <"$dir/items.vars"
echo
