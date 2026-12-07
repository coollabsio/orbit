#!/usr/bin/env bash
# Base of the w5-w5c-*.json scenarios (success cases of the routes no other scenario answers with 2xx). Same users as
# d3-prep.sh (owner, member, admin, guest, outsider) with sessions of known tokens: `Authorization: Bearer ${tok_<user>}`.
#
#   w5-w5c-prep.sh sqlite      # /tmp/w5c/base.sqlite from data/orbit.sqlite (dev seed)
#   w5-w5c-prep.sh pg            # Postgres template go_w5c_tpl (Rust migrate + seed)
#
# Both print the --var flags to pass to replay. Users: owner (test@example.com, owner), member
# (member@example.com, member), admin (admin3@example.com, admin), guest (guest3@example.com, guest), outsider
# (outsider3@example.com, no membership).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_w5c_tpl
link_token=w5c-file-link-token-00000000000000000000000000000000
email_token=w5c-email-change-token-00000000000000000000000000000000
recovery_token=w5c-recovery-token-0000000000000000000000000000000000
register_token=w5c-register-token-00000000000000000000000000000000000
totp_secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP
code_1=aaaaa-bbbbb
code_2=ccccc-ddddd
pub_token=orb_w5cp_pub_token_0000000000000000000000000000000000000000
export_token=orb_w5ce_exp_token_0000000000000000000000000000000000000000
personal_token=orb_w5cr_per_token_0000000000000000000000000000000000000000

declare -A tokens=(
  [owner]=w5c-owner-session-token-0000000000000000000000000000000000000000
  [member]=w5c-member-session-token-000000000000000000000000000000000000000
  [admin]=w5c-admin-session-token-0000000000000000000000000000000000000000
  [guest]=w5c-guest-session-token-0000000000000000000000000000000000000000
  [outsider]=w5c-outsider-session-token-00000000000000000000000000000000000
)
declare -A extra=(
  [admin]="01a23dc1-0000-7000-8000-000000005ca1|admin3@example.com|admin"
  [guest]="01a23dc1-0000-7000-8000-000000005ca2|guest3@example.com|guest"
  [outsider]="01a23dc1-0000-7000-8000-000000005ca3|outsider3@example.com|"
)
declare -A emails=([owner]=test@example.com [member]=member@example.com)

# sql_rows DIALECT WORKSPACE: the users, memberships and sessions to add. DIALECT: sqlite or pg.
sql_rows() {
  local dialect=$1 ws=$2 now=1764800000000 far=4102444800000 n=0
  for key in admin guest outsider; do
    IFS='|' read -r uid email role <<<"${extra[$key]}"
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('$uid', '$email', '$email', '$key three', '!', $now, $now);"
    if [ -n "$role" ]; then
      echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-000000005cb$n', '$ws', '$uid', '$role', $now, $now);"
    fi
    emails[$key]=$email
    n=$((n + 1))
  done
  n=0
  for key in owner member admin guest outsider; do
    local hash
    hash=$(printf '%s' "${tokens[$key]}" | sha256sum | cut -d' ' -f1)
    local blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '01a23dc1-0000-7000-8000-000000005cc$n', $blob, id, $now, $far, $far, $far FROM users WHERE email = '${emails[$key]}';"
    n=$((n + 1))
  done
  local value hash blob name scopes n=0
  for spec in "pub|tasks:read tasks:write docs:read docs:write mail:read mail:write chat:read|$pub_token" \
    "export|workspace:export|$export_token" "personal|workspace:export:personal|$personal_token"; do
    IFS='|' read -r name scopes value <<<"$spec"
    hash=$(printf '%s' "$value" | sha256sum | cut -d' ' -f1)
    blob="X'$hash'"
    [ "$dialect" = pg ] && blob="decode('$hash', 'hex')"
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, created_by, created_at, scopes, all_projects) SELECT '01a23dc1-0000-7000-8000-000000005ce$n', '$ws', 'w5c $name', $blob, '${value:0:12}', id, $now, '$scopes', 1 FROM users WHERE email = 'test@example.com';"
    n=$((n + 1))
  done
}

# seed_rows WORKSPACE: mail rows no API call can make without outside services: a failed receipt, a sent message
# of the owner with a bounced recipient and a file link (token ${link_token}).
seed_rows() {
  local ws=$1 now=1764800000000 far=4102444800000
  local owner_ms="(SELECT m.id FROM memberships m JOIN users u ON u.id = m.user_id WHERE m.workspace_id = '$ws' AND u.email = 'test@example.com')"
  local msg="(SELECT a.message_id FROM mail_attachments a ORDER BY a.id LIMIT 1)"
  echo "UPDATE mail_receipts SET status = 'failed', error = 'w5c failure', attempts = 20 WHERE id = (SELECT id FROM mail_receipts WHERE workspace_id = '$ws' ORDER BY id LIMIT 1);"
  echo "INSERT INTO mail_outbound (id, workspace_id, membership_id, mailbox_id, message_id, status, release_at, scheduled, automatic, created_at, updated_at) SELECT '01a23dc1-0000-7000-8000-000000005d01', '$ws', $owner_ms, t.mailbox_id, $msg, 'done', $now, 0, 0, $now, $now FROM mail_thread_messages tm JOIN mail_threads t ON t.id = tm.thread_id WHERE tm.message_id = $msg LIMIT 1;"
  echo "INSERT INTO mail_outbound_recipients (id, outbound_id, workspace_id, membership_id, address, kind, status, attempts, bounce_kind, released_at, created_at, updated_at) VALUES ('01a23dc1-0000-7000-8000-000000005d02', '01a23dc1-0000-7000-8000-000000005d01', '$ws', $owner_ms, 'bounced@w5c-nowhere.test', 'to', 'bounced', 1, 'hard', $now, $now, $now);"
  echo "INSERT INTO mail_file_links (id, workspace_id, outbound_id, blob_id, filename, size, token_sha256, expires_at, downloads, created_at) VALUES ('01a23dc1-0000-7000-8000-000000005d03', '$ws', '01a23dc1-0000-7000-8000-000000005d01', (SELECT id FROM attachment_blobs WHERE workspace_id = '$ws' AND deleted_at IS NULL ORDER BY id LIMIT 1), 'w5c.bin', 100, '$(printf %s "$link_token" | sha256sum | cut -d' ' -f1)', $far, 0, $now);"
  local content='[{"id":"s1","type":"paragraph","props":{},"content":[{"type":"text","text":"seed text","styles":{}}],"children":[]}]'
  echo "INSERT INTO pages (id, workspace_id, teamspace_id, title, content_json, creator_id, updated_by, created_at, updated_at) SELECT '01a23dc1-0000-7000-8000-000000005d10', '$ws', (SELECT id FROM teamspaces WHERE workspace_id = '$ws' ORDER BY position, id LIMIT 1), 'W5C seed page', '$content', id, id, $now, $now FROM users WHERE email = 'test@example.com';"
  echo "INSERT INTO page_versions (id, workspace_id, page_id, title, content_json, kind, created_by, created_at) SELECT '01a23dc1-0000-7000-8000-000000005d11', '$ws', '01a23dc1-0000-7000-8000-000000005d10', 'W5C old title', '$content', 'auto', id, $now FROM users WHERE email = 'test@example.com';"
}

# auth_rows DIALECT: users for the account steps (they sign in with the dev password), single-use tokens with known values
# (${email_token}, ${recovery_token}, ${register_token}) and an account with two-factor sign-in on (recovery codes
# ${code_1}, ${code_2}; the authenticator secret is not a real one, so only the codes work).
auth_rows() {
  local dialect=$1 now=1764800000000 far=4102444800000 n=1 name uid hash
  blob() { if [ "$dialect" = pg ]; then printf "decode('%s', 'hex')" "$1"; else printf "X'%s'" "$1"; fi; }
  sha() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
  for name in pw del em conf rec tfa totp; do
    uid=01a23dc1-0000-7000-8000-000000005cf$n
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) SELECT '$uid', 'w5c-$name@example.com', 'w5c-$name@example.com', 'W5c $name', password_hash, $now, $now FROM users WHERE email = 'test@example.com';"
    n=$((n + 1))
  done
  echo "INSERT INTO email_change_tokens (token_hash, user_id, email, normalized_email, expires_at, created_at) VALUES ($(blob "$(sha "$email_token")"), '01a23dc1-0000-7000-8000-000000005cf4', 'w5c-conf-new@example.com', 'w5c-conf-new@example.com', $far, $now);"
  echo "INSERT INTO recovery_tokens (token_hash, user_id, expires_at, created_at) VALUES ($(blob "$(sha "$recovery_token")"), '01a23dc1-0000-7000-8000-000000005cf5', $far, $now);"
  echo "INSERT INTO registration_tokens (token_hash, normalized_email, expires_at, created_at) VALUES ($(blob "$(sha "$register_token")"), 'w5c-new@example.com', $far, $now);"
  echo "INSERT INTO user_totp (user_id, secret, enabled_at, last_used_step, created_at) VALUES ('01a23dc1-0000-7000-8000-000000005cf6', $(blob 00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff), $now, 0, $now);"
  # an authenticator setup that waits for its first code (${totp_code}: made from totp_secret when the vars are printed)
  local sealed
  sealed=$(. /tmp/w5/devenv; cd "$root" && go run ./server/tools/diffharness/scenarios/w5-w5c-seal "$totp_secret")
  echo "INSERT INTO user_totp (user_id, secret, enabled_at, last_used_step, created_at) VALUES ('01a23dc1-0000-7000-8000-000000005cf7', $(blob "$sealed"), NULL, 0, $now);"
  for code in "$code_1" "$code_2"; do
    echo "INSERT INTO user_recovery_codes (user_id, code_hash, created_at) VALUES ('01a23dc1-0000-7000-8000-000000005cf6', $(blob "$(sha "${code//-/}")"), $now);"
  done
}

# import_rows DIALECT WORKSPACE: a scanned import of each source (Notion, Linear, Asana, Trello) that waits for "start",
# with a stored token that no source accepts (sealed with the app key). Start answers; the run then fails on the
# source's 401. The ids end in 5da1 to 5da4.
import_rows() {
  local dialect=$1 ws=$2 now owner seal
  now=$(date +%s%3N) # a ready import expires after 24 h: the time of the prep, before the run
  owner="(SELECT id FROM users WHERE email = 'test@example.com')"
  seal=$(. /tmp/w5/devenv; cd "$root" && go run ./server/tools/diffharness/scenarios/w5-w5c-seal w5c-fake-token)
  local token="decode('$seal', 'hex')"
  [ "$dialect" = sqlite ] && token="X'$seal'"
  local n1=11111111-1111-4111-8111-111111111111 p=01a23dc1-0000-7000-8000-00000000
  echo "INSERT INTO notion_imports (id, workspace_id, user_id, status, token_ciphertext, notion_workspace_name, tree_json, target_private, total, done, failed, created_at, updated_at) VALUES ('${p}5da1', '$ws', $owner, 'ready', $token, 'Acme Notion', '{\"nodes\":[{\"notion_id\":\"$n1\",\"kind\":\"page\",\"title\":\"Handbook\",\"icon\":null,\"parent_id\":null,\"child_count\":0}],\"truncated\":false,\"incomplete\":false}', 0, 0, 0, 0, $now, $now);"
  echo "INSERT INTO linear_imports (id, workspace_id, user_id, status, token_ciphertext, linear_user_name, tree_json, total, done, failed, created_at, updated_at) VALUES ('${p}5da2', '$ws', $owner, 'ready', $token, 'Linear User', '{\"organization\":\"Acme\",\"teams\":[{\"id\":\"t-eng\",\"key\":\"ENG\",\"name\":\"Engineering\",\"issue_count\":6,\"archived\":false}],\"truncated\":false}', 0, 0, 0, $now, $now);"
  echo "INSERT INTO asana_imports (id, workspace_id, user_id, status, token_ciphertext, asana_user_name, tree_json, total, done, failed, created_at, updated_at) VALUES ('${p}5da3', '$ws', $owner, 'ready', $token, 'Asana User', '{\"workspaces\":[{\"gid\":\"100\",\"name\":\"Acme\",\"projects\":[{\"gid\":\"200\",\"name\":\"Website\",\"archived\":false,\"team_gid\":\"300\",\"team_name\":\"Web\"}]}],\"truncated\":false}', 0, 0, 0, $now, $now);"
  echo "INSERT INTO trello_imports (id, workspace_id, user_id, status, token_ciphertext, trello_user_name, tree_json, total, done, failed, created_at, updated_at) VALUES ('${p}5da4', '$ws', $owner, 'ready', $token, 'Trello User', '{\"workspaces\":[{\"id\":\"o1\",\"name\":\"Acme\",\"boards\":[{\"id\":\"b1b1b1b1b1b1b1b1b1b1b1b1\",\"name\":\"Website\",\"archived\":false,\"card_count\":3}]}],\"truncated\":false}', 0, 0, 0, $now, $now);"
}

# totp_now: the code of ${totp_secret} for the current 30 s step (SHA-1, 6 digits).
totp_now() {
  python3 -c 'import base64,hashlib,hmac,struct,sys,time
key=base64.b32decode(sys.argv[1]); c=struct.pack(">Q",int(time.time())//30)
h=hmac.new(key,c,hashlib.sha1).digest(); o=h[-1]&15
print("%06d"%((struct.unpack(">I",h[o:o+4])[0]&0x7fffffff)%1000000))' "$totp_secret"
}

print_vars() {
  local ws=$1 thread_message=$2
  read -r thread message attachment <<<"$thread_message"
  printf -- '--var ws=%s' "$ws"
  for key in owner member admin guest outsider; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  printf -- ' --var tok_pub=%s --var tok_export=%s --var tok_personal=%s --var email_token=%s --var recovery_token=%s --var register_token=%s --var totp_code=%s --var code_1=%s --var code_2=%s --var link_token=%s --var outbound=01a23dc1-0000-7000-8000-000000005d01 --var recipient=01a23dc1-0000-7000-8000-000000005d02 --var page=01a23dc1-0000-7000-8000-000000005d10 --var page_version=01a23dc1-0000-7000-8000-000000005d11 --var link=01a23dc1-0000-7000-8000-000000005d03 --var thread=%s --var message=%s --var attachment=%s' "$pub_token" "$export_token" "$personal_token" "$email_token" "$recovery_token" "$register_token" "$(totp_now)" "$code_1" "$code_2" "$link_token" "$thread" "$message" "$attachment"
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/w5c
  rm -f /tmp/w5c/base.sqlite
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup /tmp/w5c/base.sqlite"
  ws=$(sqlite3 /tmp/w5c/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows sqlite "$ws" | sqlite3 /tmp/w5c/base.sqlite
  seed_rows "$ws" | sqlite3 /tmp/w5c/base.sqlite
  auth_rows sqlite | sqlite3 /tmp/w5c/base.sqlite
  import_rows sqlite "$ws" | sqlite3 /tmp/w5c/base.sqlite
  echo "snapshot: /tmp/w5c/base.sqlite" >&2
  print_vars "$ws" "$(sqlite3 /tmp/w5c/base.sqlite "SELECT tm.thread_id || ' ' || tm.message_id || ' ' || (SELECT id FROM mail_attachments ORDER BY id LIMIT 1) FROM mail_thread_messages tm WHERE tm.message_id = (SELECT message_id FROM mail_attachments ORDER BY id LIMIT 1) LIMIT 1")"
  ;;
pg)
  psql "$pg_root/postgres" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  key=$(. /tmp/w5/devenv; printf %s "$ORBIT_APP_KEY")
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  ws=$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")
  sql_rows pg "$ws" | psql "$pg_root/$tpl" -q >&2
  seed_rows "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  auth_rows pg | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  import_rows pg "$ws" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws" "$(psql "$pg_root/$tpl" -Atc "SELECT tm.thread_id || ' ' || tm.message_id || ' ' || (SELECT id FROM mail_attachments ORDER BY id LIMIT 1) FROM mail_thread_messages tm WHERE tm.message_id = (SELECT message_id FROM mail_attachments ORDER BY id LIMIT 1) LIMIT 1" | tr '|' ' ')"
  ;;
vars-sqlite) print_vars "$(sqlite3 /tmp/w5c/base.sqlite "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")" "$(sqlite3 /tmp/w5c/base.sqlite "SELECT tm.thread_id || ' ' || tm.message_id || ' ' || (SELECT id FROM mail_attachments ORDER BY id LIMIT 1) FROM mail_thread_messages tm WHERE tm.message_id = (SELECT message_id FROM mail_attachments ORDER BY id LIMIT 1) LIMIT 1")" ;;
vars-pg) print_vars "$(psql "$pg_root/$tpl" -Atc "SELECT id FROM workspaces ORDER BY created_at LIMIT 1")" "$(psql "$pg_root/$tpl" -Atc "SELECT tm.thread_id || ' ' || tm.message_id || ' ' || (SELECT id FROM mail_attachments ORDER BY id LIMIT 1) FROM mail_thread_messages tm WHERE tm.message_id = (SELECT message_id FROM mail_attachments ORDER BY id LIMIT 1) LIMIT 1" | tr '|' ' ')" ;;
*)
  echo "usage: $0 sqlite|pg|vars-sqlite|vars-pg" >&2
  exit 2
  ;;
esac
