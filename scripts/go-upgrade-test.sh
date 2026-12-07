#!/usr/bin/env bash
# Upgrade test for the Go server (docs/specs/2026-12-03-go-backend.md, P6): the user path from the last released Rust
# image to the Go image on the same volume and database, and back.
#
#   scripts/go-upgrade-test.sh [sqlite|postgres|all]   (default: all)
#
# For each database: the Rust image starts on a new volume, the initial setup and content go through the HTTP API
# (scripts/go-upgrade-test.ts), and an admin backup is made. Then the Go image starts on the same volume with the
# same environment and must read everything back the same (JSON, file bytes, collab documents), list and restore
# the Rust backup, and pass its healthcheck. Last, the rollback: the Rust image starts again on the same data and
# must read everything, and read the backup that Go made.
#
# Environment:
#   RUST_IMAGE  default ghcr.io/coollabsio/orbit:<latest v* tag>
#   GO_IMAGE    default orbit-go:local (built with Dockerfile.go when missing)
#   PREFIX      container, volume and work dir prefix (default orbit-upgrade-test)
#   PG_DB       Postgres database name (default orbit_upgrade_test)
#   PG_ADMIN    URL of a Postgres 17+ role that can create databases (default postgres://orbit:orbit@127.0.0.1:15432/orbit)
#   PORT        HTTP port on the host (default 24310); PORT+1 is the SMTP port
#   KEEP=1      keep the containers, volumes and database at the end
# The containers use host networking, so Orbit reaches a Postgres that listens on 127.0.0.1 only.
set -uo pipefail
cd "$(dirname "$0")/.."

backends=${1:-all}
[[ $backends == all ]] && backends="sqlite postgres"
rust_image=${RUST_IMAGE:-ghcr.io/coollabsio/orbit:$(git tag --list 'v*' --sort=-v:refname | head -1 | sed 's/^v//')}
go_image=${GO_IMAGE:-orbit-go:local}
prefix=${PREFIX:-orbit-upgrade-test}
pg_db=${PG_DB:-orbit_upgrade_test}
pg_admin=${PG_ADMIN:-postgres://orbit:orbit@127.0.0.1:15432/orbit}
port=${PORT:-24310}
base=http://127.0.0.1:$port
work=$(mktemp -d "/tmp/$prefix.XXXXXX")
client=(bun scripts/go-upgrade-test.ts)
failures=()

log() { printf '\n== %s\n' "$*"; }
check() { # check <description> <command...>: runs the command, records a failure, never stops the run
  local what=$1; shift
  if "$@"; then echo "PASS $what"; else echo "FAIL $what"; failures+=("$backend: $what"); return 1; fi
}

cleanup_backend() {
  docker rm -fv "$prefix-$1" >/dev/null 2>&1
  docker volume rm "$prefix-$1-data" "$prefix-$1-backups" >/dev/null 2>&1
  [[ $1 == postgres ]] && psql -q "$pg_admin" -c "DROP DATABASE IF EXISTS $pg_db WITH (FORCE)" >/dev/null 2>&1
  return 0
}

# start <image>: runs the server on the backend's volumes; then wait_healthy waits for the image HEALTHCHECK.
start() {
  docker run -d --name "$prefix-$backend" --network host --env-file "$work/$backend.env" \
    -v "$prefix-$backend-data:/var/lib/orbit" -v "$prefix-$backend-backups:/var/backups/orbit" "$1" >/dev/null
}
wait_healthy() {
  local status
  for _ in $(seq 1 90); do
    status=$(docker inspect "$prefix-$backend" --format '{{.State.Status}} {{.State.Health.Status}}')
    [[ $status == 'running healthy' ]] && return 0
    [[ $status == running* ]] || break
    sleep 1
  done
  echo "container is '$status'; last log lines:" >&2
  docker logs --tail 20 "$prefix-$backend" >&2
  return 1
}
runs=0
stop() { # keeps the server log as <backend>.<n>.<image>.log
  runs=$((runs + 1))
  local image; image=$(docker inspect "$prefix-$backend" --format '{{.Config.Image}}')
  docker stop -t 40 "$prefix-$backend" >/dev/null
  docker logs "$prefix-$backend" >"$work/$backend.$runs.${image//[\/:]/_}.log" 2>&1
  docker rm "$prefix-$backend" >/dev/null
}
# cli <image> <args...>: a one-off CLI run on the backend's data while no server runs.
cli() {
  local image=$1; shift
  docker run --rm --network host --env-file "$work/$backend.env" \
    -v "$prefix-$backend-data:/var/lib/orbit" -v "$prefix-$backend-backups:/var/backups/orbit" "$image" "$@"
}
dump() { "${client[@]}" dump "$base" "$work/$backend.state.json" "$work/$backend.$1.json"; }
same_as() { "${client[@]}" compare "$work/$backend.$1.json" "$work/$backend.$2.json" ${3:-}; } # same_as <before> <after> [--restored]
schema_current() { # schema_current <image>: `migrate status` on the stopped data
  local out; out=$(cli "$1" migrate status 2>&1); echo "$out" | tail -3
  [[ $out == *'database schema is current'* ]]
}
[[ ${KEEP:-} == 1 ]] || trap 'for b in sqlite postgres; do cleanup_backend "$b"; done' EXIT

if ! docker image inspect "$go_image" >/dev/null 2>&1; then
  log "build $go_image"
  docker build --build-arg "ORBIT_VERSION=$(bash scripts/version.sh)" -t "$go_image" . || exit 1
fi
docker image inspect "$rust_image" >/dev/null 2>&1 || docker pull "$rust_image" || exit 1
echo "Rust image: $rust_image   Go image: $go_image   work dir: $work"

log "CLI: the same commands and options"
backend=cli
docker run --rm "$rust_image" --help >"$work/rust.help" 2>&1
docker run --rm "$go_image" --help >"$work/go.help" 2>&1
check "orbit --help is the same" diff "$work/rust.help" "$work/go.help"

for backend in $backends; do
  log "$backend: clean start"
  cleanup_backend "$backend"
  app_key=$(openssl rand -base64 32)
  {
    echo ORBIT_PORT="$port"
    echo ORBIT_PUBLIC_ORIGIN=https://orbit.test
    echo ORBIT_TRUSTED_PROXIES=127.0.0.1/32
    echo ORBIT_APP_KEY="$app_key"
    echo ORBIT_UPDATE_CHECK=false
    echo ORBIT_MAIL_ENABLED=true
    echo ORBIT_MAIL_MODE=direct
    echo ORBIT_MAIL_HOSTNAME=mx.upgrade.example
    echo ORBIT_MAIL_SMTP_PORT=$((port + 1))
  } >"$work/$backend.env"
  if [[ $backend == postgres ]]; then
    psql -q "$pg_admin" -c "CREATE DATABASE $pg_db TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" || exit 1
    echo "ORBIT_DATABASE_URL=${pg_admin%/*}/$pg_db" >>"$work/$backend.env"
  fi

  log "$backend: Rust ($rust_image) setup and content"
  start "$rust_image"
  check "Rust starts healthy" wait_healthy
  token=$(docker logs "$prefix-$backend" 2>&1 | grep -o 'setup?token=[A-Za-z0-9_-]*' | head -1 | cut -d= -f2)
  check "Rust setup and content through the API" "${client[@]}" seed "$base" "$token" "$work/$backend.state.json" || { stop; continue; }
  check "Rust reads its own content" dump rust
  backup=$(sed -n 's/.*"backup": "\(.*\)".*/\1/p' "$work/$backend.state.json")
  stop

  log "$backend: upgrade to Go ($go_image)"
  check "Go: migrate status reports the schema current" schema_current "$go_image"
  start "$go_image"
  check "Go starts healthy with the Rust data (image HEALTHCHECK)" wait_healthy
  check "Go: sign-in, API token, JSON, files, collab and the Rust backup read the same" eval 'dump go && same_as rust go'
  check "Go lists the Rust backup ($backup)" eval "docker exec $prefix-$backend /orbit backup list 2>/dev/null | grep -q $backup"
  stop
  check "Go verifies the Rust backup" cli "$go_image" backup verify "$backup"
  check "Go restores the Rust backup" eval "cli $go_image backup restore $backup | tee $work/$backend.restore.log"
  safety=$(grep -oE '[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}' "$work/$backend.restore.log" | grep -v "$backup" | head -1)
  start "$go_image"
  check "Go starts healthy after the restore" wait_healthy
  check "Go reads the same content after the restore, with new collab epochs" eval 'dump go-restored && same_as rust go-restored --restored'
  stop

  log "$backend: rollback to Rust ($rust_image)"
  check "Rust: migrate status reports the schema current" schema_current "$rust_image"
  start "$rust_image"
  check "Rust starts healthy after Go" wait_healthy
  check "Rust reads the same content as Go last did" eval 'dump rust-rollback && same_as go-restored rust-rollback'
  if [[ -n $safety ]]; then
    check "Rust lists the backup that Go made ($safety)" eval "docker exec $prefix-$backend /orbit backup list 2>/dev/null | grep -q $safety"
    stop
    check "Rust verifies the backup that Go made" cli "$rust_image" backup verify "$safety"
  else
    echo "FAIL no safety backup ID in the Go restore output"; failures+=("$backend: no safety backup ID")
    stop
  fi
done

log summary
echo "work dir with dumps and logs: $work"
for file in "$work"/*.log; do
  count=$(grep -cE '"level":"(ERROR|WARN)"' "$file")
  ((count)) && echo "$count ERROR/WARN lines in $(basename "$file")"
done
if ((${#failures[@]})); then printf 'FAIL %s\n' "${failures[@]}"; exit 1; fi
echo "PASS upgrade and rollback: $backends"
