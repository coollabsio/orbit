#!/usr/bin/env bash
# Records the web e2e tests through the diffharness proxy, on a fresh database like `just e2e`, but on
# ports of its own. Usage: record-e2e.sh OUT.json [playwright args, e.g. foundation-tasks]
set -euo pipefail
root=$(git rev-parse --show-toplevel)
out=$(realpath -m "$1")
shift
export DIFFH_WEB_PORT=${DIFFH_WEB_PORT:-25830} DIFFH_PROXY_PORT=${DIFFH_PROXY_PORT:-25831}
origin=http://127.0.0.1:$DIFFH_WEB_PORT
work=$(mktemp -d)
recorder=""
cleanup() {
  [ -z "$recorder" ] || { kill -INT "$recorder" 2>/dev/null || true; wait "$recorder" || true; }
  rm -rf "$work"
}
trap cleanup EXIT
cd "$root"
go build -o "$work/diffh" ./server/tools/diffharness
"$work/diffh" record --out "$out" --fresh --setup-url-file "$work/setup-url" --origin "$origin" \
  --listen "127.0.0.1:$DIFFH_PROXY_PORT" &
recorder=$!
for _ in $(seq 100); do
  curl -s -o /dev/null "http://127.0.0.1:$DIFFH_PROXY_PORT/health/live" && break
  sleep 0.3
done
(cd apps/web && ORBIT_SETUP_URL="$(cat "$work/setup-url")" bun x playwright test \
  --config "$root/server/tools/diffharness/playwright.e2e.config.ts" "$@")
