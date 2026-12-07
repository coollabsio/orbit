#!/usr/bin/env bash
# Base of d8a-core.json (public API core: auth, me, projects, tasks, comments, docs, chat, exports, idempotency,
# pagination). It is d8a-content-prep.sh plus three tokens: chat (chat:read), export (workspace:export) and personal
# (workspace:export:personal), all of test@example.com.
#
#   d8a-core-prep.sh sqlite|pg|drop     # prints the --var flags for replay
set -euo pipefail
here=$(dirname "$0")
pg=postgres://orbit:orbit@127.0.0.1:15432/go_d8a_a_tpl
vars=$("$here/d8a-content-prep.sh" "$1")
[ "$1" = drop ] && exit 0
ws=$(sed -n 's/.*--var ws=\([^ ]*\).*/\1/p' <<<"$vars")
extra=""
rows=""
for spec in "chat|01a23dc1-0000-7000-8000-0000000d8ac1|chat:read" \
  "export|01a23dc1-0000-7000-8000-0000000d8ac2|workspace:export" \
  "personal|01a23dc1-0000-7000-8000-0000000d8ac3|workspace:export:personal"; do
  IFS='|' read -r name tid scopes <<<"$spec"
  value=$(printf 'orb_d8ac_%s_token_00000000000000000000000000000000' "$name")
  hash=$(printf '%s' "$value" | sha256sum | cut -d' ' -f1)
  blob="X'$hash'"
  [ "$1" = pg ] && blob="decode('$hash', 'hex')"
  rows+="INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, scopes, all_projects) SELECT '$tid', '$ws', 'd8a $name', $blob, '${value:0:12}', id, 1764800000000, '$scopes', 1 FROM users WHERE email = 'test@example.com';"$'\n'
  extra+=" --var tok_$name=$value"
done
if [ "$1" = sqlite ]; then
  sqlite3 /tmp/d8a-content/base.sqlite <<<"$rows"
else
  psql "$pg" -q -v ON_ERROR_STOP=1 <<<"$rows" >&2
fi
echo "$vars$extra"
