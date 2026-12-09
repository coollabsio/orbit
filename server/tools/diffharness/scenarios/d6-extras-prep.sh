#!/usr/bin/env bash
# Builds the base databases of the d6-chat-extras-*.json scenarios: the D6 base of d6-prep.sh, plus two incoming
# webhooks in the default channel with known secrets (a URL secret is shown once and cannot be captured alone):
# "Reader" (events on, so its secret reads the channel) and "Poster" (events off).
#
#   d6-extras-prep.sh sqlite     # /tmp/d6c2/base.sqlite
#   d6-extras-prep.sh pg         # Postgres template go_d6_c2_template
#
# Both print the --var flags to pass to replay (d6-prep.sh's).
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d6_c2_template
reader_secret=d6c2-reader-secret-00000000000000000000000000
poster_secret=d6c2-poster-secret-00000000000000000000000000

# webhook_rows DIALECT WORKSPACE OWNER CHANNEL: the two planted webhooks.
webhook_rows() {
  local dialect=$1 ws=$2 owner=$3 channel=$4 now=1764800000000
  for row in "01a23dc1-0000-7000-8000-00000000d6e1|Reader|$reader_secret|1" \
             "01a23dc1-0000-7000-8000-00000000d6e2|Poster|$poster_secret|0"; do
    IFS='|' read -r hid name secret events <<<"$row"
    local hash blob
    hash=$(printf '%s' "$secret" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO chat_webhooks (id, workspace_id, conversation_id, name, secret_hash, created_by, created_at, events) VALUES ('$hid', '$ws', '$channel', '$name', $blob, '$owner', $now, $events);"
  done
}

case "${1:-}" in
sqlite)
  vars=$(bash "$here/d6-prep.sh" sqlite)
  rm -f /tmp/d6c2/base.sqlite
  mkdir -p /tmp/d6c2
  cp /tmp/d6/base.sqlite /tmp/d6c2/base.sqlite
  db=/tmp/d6c2/base.sqlite
  ws=$(sqlite3 "$db" "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  owner=$(sqlite3 "$db" "SELECT id FROM users WHERE email = 'test@example.com'")
  channel=$(sqlite3 "$db" "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND is_default = 1")
  webhook_rows sqlite "$ws" "$owner" "$channel" | sqlite3 "$db"
  echo "snapshot: $db" >&2
  echo "$vars"
  ;;
pg)
  # d6-prep.sh with this script's template name, so C1's template stays as it is.
  vars=$(sed "s/^tpl=go_d6_chat_template$/tpl=$tpl/" "$here/d6-prep.sh" | (cd "$here" && bash -s pg))
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  owner=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM users WHERE email = 'test@example.com'")
  channel=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM chat_conversations WHERE workspace_id = '$ws' AND is_default = 1")
  webhook_rows pg "$ws" "$owner" "$channel" | psql "$pg_root/$tpl" -q >&2
  echo "pg template: $tpl" >&2
  echo "$vars"
  ;;
*)
  echo "usage: $0 sqlite|pg" >&2
  exit 2
  ;;
esac
