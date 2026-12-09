#!/usr/bin/env bash
# Base of the w5-w5e-*.json scenarios (MCP gaps, OAuth, token scopes): the d8b-mcp base plus planted OAuth rows
# (an expired authorization code, tokens with an expired access or refresh token).
#
#   w5-w5e-prep.sh sqlite   # /tmp/w5e-base/base.sqlite
#   w5-w5e-prep.sh pg       # Postgres template go_w5e_tpl
#
# Prints the --var flags (the d8b-mcp ones, plus the planted tokens), the snapshot or template and the attachments folder.
set -euo pipefail
here=$(dirname "$0")
dir=${W5E_DIR:-/tmp/w5e-base}
tpl=${W5E_TPL:-go_w5e_tpl}
pg_root=postgres://orbit:orbit@127.0.0.1:15432
origin=http://127.0.0.1:8888
now=1764800000000 ; far=4102444800000 ; past=1764800000001
h() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
blob() { if [ "$1" = pg ]; then echo "decode('$2', 'hex')"; else echo "X'$2'"; fi; }

# rows DIALECT WORKSPACE
rows() {
  local d=$1 ws=$2 g=01a23dc1-0000-7000-8000-0000005e0001 c=orbit-client-w5e
  echo "INSERT INTO oauth_clients (id, name, redirect_uris, created_at) VALUES ('$c', 'Planted client', '[\"http://127.0.0.1:33418/callback\"]', $now);"
  echo "INSERT INTO oauth_grants (id, client_id, user_id, workspace_id, project_ids, resource, scope, created_at, mcp_scopes, all_projects, group_id) SELECT '$g', '$c', u.id, '$ws', '[]', '$origin/mcp', 'tasks:read', $now, 'tasks:write docs:read', 1, '$g' FROM users u WHERE u.email = 'test@example.com';"
  # access valid + refresh valid, access expired + refresh valid, access valid + refresh expired, both expired.
  local n=0 spec
  for spec in "live:$far:$far" "oldaccess:$past:$far" "oldrefresh:$far:$past" "dead:$past:$past"; do
    IFS=: read -r k a r <<<"$spec"
    echo "INSERT INTO oauth_tokens (access_hash, refresh_hash, grant_id, access_expires_at, refresh_expires_at) VALUES ($(blob $d $(h orbit-mcp-a-w5e-$k)), $(blob $d $(h orbit-mcp-r-w5e-$k)), '$g', $a, $r);"
    n=$((n + 1))
  done
  # An expired authorization code, and a used one (a replay revokes the connection).
  echo "INSERT INTO oauth_requests (id, client_id, redirect_uri, state, pkce, resource, user_id, expires_at, code_hash, grant_id, used_at, mcp_scopes) SELECT '01a23dc1-0000-7000-8000-0000005e0002', '$c', 'http://127.0.0.1:33418/callback', NULL, 'x', '$origin/mcp', u.id, $past, $(blob $d $(h w5e-expired-code)), '$g', NULL, '' FROM users u WHERE u.email = 'test@example.com';"
}
vars() { printf -- '--var w5e_client=orbit-client-w5e'; for k in live oldaccess oldrefresh dead; do printf -- ' --var w5e_a_%s=orbit-mcp-a-w5e-%s --var w5e_r_%s=orbit-mcp-r-w5e-%s' $k $k $k $k; done; printf -- ' --var w5e_expired_code=w5e-expired-code\n'; }

case "${1:-}" in
sqlite)
  D8B_MCP_DIR=$dir "$here/d8b-mcp-prep.sh" sqlite >"$dir.vars" 2>"$dir.err" || { cat "$dir.err" >&2; exit 1; }
  ws=$(sed -n 's/.*--var ws=\([^ ]*\).*/\1/p' "$dir.vars")
  { echo "PRAGMA foreign_keys = OFF;"; rows sqlite "$ws"; } | sqlite3 "$dir/base.sqlite"
  echo "snapshot: $dir/base.sqlite" >&2; echo "attachments: $dir/attachments" >&2
  echo "$(cat "$dir.vars") $(vars)"
  ;;
pg)
  D8B_MCP_DIR=$dir D8B_MCP_TPL=$tpl "$here/d8b-mcp-prep.sh" pg >"$dir.vars" 2>"$dir.err" || { cat "$dir.err" >&2; exit 1; }
  ws=$(sed -n 's/.*--var ws=\([^ ]*\).*/\1/p' "$dir.vars")
  rows pg "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2; echo "attachments: $dir/pg-attachments" >&2
  echo "$(cat "$dir.vars") $(vars)"
  ;;
*) echo "usage: $0 sqlite|pg" >&2; exit 2 ;;
esac
