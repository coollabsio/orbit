#!/usr/bin/env bash
# Builds the base database of the d10-github-*.json scenarios (GitHub and Discord integrations).
#
#   d10-github-prep.sh sqlite    # /tmp/d10g/base.sqlite (Rust migrate + seed with the GitHub demo)
#   d10-github-prep.sh pg        # Postgres template go_d10_g_template (the same)
#   d10-github-prep.sh bins      # /tmp/d10g/rust-orbit and /tmp/d10g/go-orbit: the servers with the demo GitHub on
#
# sqlite and pg print the --var flags to pass to replay. Each server starts its own in-process stand-in for GitHub
# with the same sample data (ORBIT_DEV_DEMO_GITHUB=1, development only): Rust cannot call any other local GitHub.
# The harness drops ORBIT_DEV_* from the environment it passes on, so the bins wrappers set the flag (and start
# both servers at the same whole second, as the demo dates its sample data from the second it starts in):
#
#   d10-github-prep.sh bins
#   diffh replay --a-bin /tmp/d10g/rust-orbit --b-bin /tmp/d10g/go-orbit --config scenarios/d10-github-config.json \
#     --snapshot /tmp/d10g/base.sqlite $(d10-github-prep.sh sqlite) scenarios/d10-github-*.json
#
# The seed connects test@example.com (owner) as orbit-dev and member@example.com (member) as mia-chen, stores the
# demo app 999001 (webhook secret demo-webhook-secret) and links pull request acme/orbit#482 to a task.
# Users added here: guest (guest of the workspace, no project), outsider (no membership), admin2 (owner of a
# second workspace with no GitHub App, and of ws3, whose App has no OAuth client and unreadable secrets), member2 (member, not connected to GitHub). API tokens of test@example.com:
# tw (tasks:write, the seeded project only), tall (tasks:write, all projects), tr (tasks:read only).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d10_g_template
p=01a23dc1-0000-7000-8000-000000d10

declare -A tokens=(
  [owner]=d10g-owner-session-token-00000000000000000000000000000000000000
  [member]=d10g-member-session-token-0000000000000000000000000000000000000
  [guest]=d10g-guest-session-token-00000000000000000000000000000000000000
  [outsider]=d10g-outsider-session-token-000000000000000000000000000000000
  [admin2]=d10g-admin2-session-token-0000000000000000000000000000000000000
  [member2]=d10g-member2-session-token-000000000000000000000000000000000000
)
declare -A api=(
  [tw]=orb_d10g-tasks-write-project-token-000000000000000
  [tall]=orb_d10g-tasks-write-all-projects-token-0000000000
  [tr]=orb_d10g-tasks-read-token-0000000000000000000000000
)

hash_sql() { # hash_sql DIALECT TOKEN
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

sql_rows() { # sql_rows DIALECT WORKSPACE PROJECT
  local dialect=$1 ws=$2 project=$3 now=1764800000000 far=4102444800000 n=0
  for key in guest outsider admin2 member2; do
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, created_at, updated_at) VALUES ('${p}a0$n', '${key}10g@example.com', '${key}10g@example.com', '$key ten g', '!', $now, $now);"
    n=$((n + 1))
  done
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}b00', '$ws', '${p}a00', 'guest', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}b02', '$ws', '${p}a03', 'member', $now, $now);"
  echo "BEGIN;"
  [ "$dialect" = pg ] && echo "SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('${p}f01', 'Second ten g', '${p}b01', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}b01', '${p}f01', '${p}a02', 'owner', $now, $now);"
  echo "COMMIT;"
  # ws3: an App made before Orbit asked for its OAuth client (no client_id); its secrets cannot be decrypted.
  echo "BEGIN;"
  [ "$dialect" = pg ] && echo "SET CONSTRAINTS ALL DEFERRED;"
  echo "INSERT INTO workspaces (id, name, owner_membership_id, created_at, updated_at) VALUES ('${p}f03', 'Third ten g', '${p}b03', $now, $now);"
  echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${p}b03', '${p}f03', '${p}a02', 'owner', $now, $now);"
  echo "COMMIT;"
  local junk="X'00'"
  [ "$dialect" = pg ] && junk="decode('00', 'hex')"
  echo "INSERT INTO github_apps (workspace_id, app_id, slug, private_key_encrypted, webhook_secret_encrypted, created_at) VALUES ('${p}f03', 999003, 'old-app', $junk, $junk, $now);"
  n=0
  for key in owner member guest outsider admin2 member2; do
    local who
    case $key in
    owner) who="email = 'test@example.com'" ;;
    member) who="email = 'member@example.com'" ;;
    *) who="email = '${key}10g@example.com'" ;;
    esac
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '${p}c0$n', $(hash_sql "$dialect" "${tokens[$key]}"), id, $now, $far, $far, $far FROM users WHERE $who;"
    n=$((n + 1))
  done
  n=0
  for key in tw tall tr; do
    local scopes=tasks:write all=0
    [ "$key" = tr ] && scopes=tasks:read
    [ "$key" = tall ] && all=1
    echo "INSERT INTO api_tokens (id, workspace_id, name, token_hash, token_prefix, scopes, created_by, created_at, all_projects) SELECT '${p}d0$n', '$ws', 'd10g $key', $(hash_sql "$dialect" "${api[$key]}"), '${api[$key]:0:12}', '$scopes', id, $now, $all FROM users WHERE email = 'test@example.com';"
    [ "$key" = tall ] || echo "INSERT INTO api_token_projects (token_id, project_id) VALUES ('${p}d0$n', '$project');"
    n=$((n + 1))
  done
}

print_vars() { # print_vars WORKSPACE PROJECT
  [ -n "$1" ] && [ -n "$2" ] || { echo "no seeded GitHub project connection" >&2; exit 1; }
  printf -- '--var ws=%s --var project=%s --var ws2=%s --var ws3=%s' "$1" "$2" "${p}f01" "${p}f03"
  for key in owner member guest outsider admin2 member2; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  for key in tw tall tr; do printf -- ' --var api_%s=%s' "$key" "${api[$key]}"; done
  echo
}

app_key() {
  local pid
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p'
}

# seed ENV...: Rust migrate and seed with the GitHub demo, on the database the arguments name.
seed() {
  local key
  key=$(app_key)
  env ORBIT_APP_KEY="$key" ORBIT_ENV=development ORBIT_DEV_DEMO_GITHUB=1 "$@" "$root/target/debug/orbit" migrate run >&2
  env ORBIT_APP_KEY="$key" ORBIT_ENV=development ORBIT_DEV_DEMO_GITHUB=1 "$@" "$root/target/debug/orbit" seed >&2
}

ids_query="SELECT workspace_id || ' ' || project_id FROM github_project_connections"

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d10g
  rm -f /tmp/d10g/base.sqlite /tmp/d10g/base.sqlite-wal /tmp/d10g/base.sqlite-shm
  seed ORBIT_DATABASE_PATH=/tmp/d10g/base.sqlite
  read -r ws project <<<"$(sqlite3 /tmp/d10g/base.sqlite "$ids_query")"
  sql_rows sqlite "$ws" "$project" | sqlite3 -bail -cmd "PRAGMA foreign_keys = ON" /tmp/d10g/base.sqlite
  sqlite3 /tmp/d10g/base.sqlite "PRAGMA wal_checkpoint(TRUNCATE)" >/dev/null
  echo "snapshot: /tmp/d10g/base.sqlite" >&2
  print_vars "$ws" "$project"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  seed ORBIT_DATABASE_URL="$pg_root/$tpl"
  read -r ws project <<<"$(psql "$pg_root/$tpl" -Atc "$ids_query")"
  sql_rows pg "$ws" "$project" | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "$ws" "$project"
  ;;
bins)
  mkdir -p /tmp/d10g
  (cd "$root" && go build -tags webdist -o /tmp/d10g/go-orbit-bin ./server/cmd/orbit)
  for side in rust go; do
    bin=$root/target/debug/orbit
    [ "$side" = go ] && bin=/tmp/d10g/go-orbit-bin
    # The demo dates its sample data from the second it starts in, and both sides start at once: wait for the
    # next whole second, so both demos start in the same one.
    printf '#!/usr/bin/env bash\nns=$(date +%%N)\nsleep "0.$(printf %%09d $((1000000000 - 10#$ns)))"\nORBIT_DEV_DEMO_GITHUB=1 exec %s "$@"\n' "$bin" >/tmp/d10g/$side-orbit
    chmod +x /tmp/d10g/$side-orbit
  done
  echo "bins: /tmp/d10g/rust-orbit /tmp/d10g/go-orbit" >&2
  ;;
*)
  echo "usage: $0 sqlite|pg|bins" >&2
  exit 2
  ;;
esac
