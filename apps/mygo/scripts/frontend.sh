#!/bin/sh
# Builds apps/web and copies it into internal/shell/dist, which the app embeds. mygo.json's buildCommand runs it
# from apps/mygo; ORBIT_WEB_DIST skips the build and copies that directory instead.
set -eu
cd "$(dirname "$0")/.."
dist=${ORBIT_WEB_DIST:-}
if [ -z "$dist" ]; then
  bun run --cwd ../web build
  dist=../web/dist
fi
[ -f "$dist/index.html" ] || { echo "frontend.sh: $dist/index.html is missing" >&2; exit 1; }
find internal/shell/dist -mindepth 1 -maxdepth 1 ! -name .gitkeep -exec rm -rf {} +
cp -R "$dist/." internal/shell/dist/
# The Orbit release the page comes from, which the page compares with the server's (an older server gets a notice).
[ -f "$dist/orbit-version" ] || bash ../../scripts/version.sh > internal/shell/dist/orbit-version
