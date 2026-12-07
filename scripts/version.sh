#!/usr/bin/env bash
# Prints the Orbit version: `"version"` in apps/web/package.json (the same number as the web build shows).
# `--stdin` prints the version of the apps/web/package.json on standard input (the release workflow reads an older commit).
# With a version (for example `0.2.0`), sets it in apps/web/package.json, bun.lock and the default of `version` in
# server/cmd/orbit/main.go (the value of a build without `-ldflags -X main.version`).
# `scripts/release.sh` sets the version of a release; see RELEASE.md.
set -euo pipefail
cd "$(dirname "$0")/.."

read_version() {
  sed -n 's/^  "version": "\([^"]*\)",$/\1/p' | head -n 1
}

current() {
  read_version < apps/web/package.json
}

# Replaces the first `"version": "…"` in file $1 after the line that matches $2.
set_json_version() {
  awk -v new="$new" -v after="$2" '
    index($0, after) { found = 1 }
    found && !done && /"version": "[^"]*"/ { sub(/"version": "[^"]*"/, "\"version\": \"" new "\""); done = 1 }
    { print }
  ' "$1" > "$1.tmp"
  mv "$1.tmp" "$1"
}

if [ "${1:-}" = --stdin ]; then
  read_version
  exit 0
fi

if [ $# -eq 0 ]; then
  version=$(current)
  [ -n "$version" ] || { echo 'no "version" in apps/web/package.json' >&2; exit 1; }
  echo "$version"
  exit 0
fi

new=$1
if ! [[ $new =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
  echo "'$new' is not a version such as 1.2.3 or 1.2.3-rc.1" >&2
  exit 1
fi
set_json_version apps/web/package.json '"name": "web"'
set_json_version bun.lock '"apps/web": {'
sed -i "s/^var version = \"[^\"]*\"/var version = \"$new\"/" server/cmd/orbit/main.go
echo "Orbit version: $(current)"
