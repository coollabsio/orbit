#!/usr/bin/env bash
set -uo pipefail

api_port=${ORBIT_DEV_API_PORT:-8080}
web_port=${ORBIT_DEV_WEB_PORT:-8888}
public_origin=${ORBIT_PUBLIC_ORIGIN:-http://127.0.0.1:${web_port}}
marker=$(mktemp)
backend_pid=""

stop_backend() {
    if [ -n "$backend_pid" ]; then
        kill "$backend_pid" 2>/dev/null || true
        wait "$backend_pid" 2>/dev/null || true
        backend_pid=""
    fi
}

cleanup() {
    stop_backend
    rm -f "$marker"
}
trap 'cleanup; exit 0' INT TERM
trap cleanup EXIT

# The Go server: built to target/go/orbit, with the web build embedded when apps/web/dist has one.
start_backend() {
    touch "$marker"
    (
        child_pid=""
        trap '[ -z "$child_pid" ] || kill "$child_pid" 2>/dev/null; wait 2>/dev/null; exit 0' INT TERM
        tags=()
        [ -f apps/web/dist/orbit-build.json ] && tags=(-tags webdist)
        go build "${tags[@]}" -o target/go/orbit ./server/cmd/orbit || exit 1
        ORBIT_ENV=development target/go/orbit migrate run --seed || exit 1
        ORBIT_ENV=development target/go/orbit serve --listen "127.0.0.1:${api_port}" --origin "$public_origin" &
        child_pid=$!
        wait "$child_pid"
    ) &
    backend_pid=$!
}

changed_sources() {
    find go.mod go.sum server apps/server/migrations apps/web/embed.go apps/web/embed_none.go packages/api/embed.go \
        packages/api/src/generated/openapi.json \
        -type f \( -name '*.go' -o -name '*.sql' -o -name 'go.mod' -o -name 'go.sum' -o -name '*.json' \) \
        -newer "$marker" -print -quit | grep -q .
}

start_backend
while true; do
    sleep 0.5
    if changed_sources; then
        printf '\nBackend source changed. Rebuilding and restarting Orbit...\n' >&2
        stop_backend
        start_backend
    elif [ -n "$backend_pid" ] && ! kill -0 "$backend_pid" 2>/dev/null; then
        wait "$backend_pid" 2>/dev/null || true
        backend_pid=""
        printf '\nOrbit stopped. Change a backend source file to rebuild it.\n' >&2
    fi
done
