#!/bin/bash
# seed-compare.sh <sqlite|pg> <command…>: runs the command on a fresh database with Rust and with Go, prints both
# outputs and exit codes, and diffs the databases with diffh dbdiff.
set -u
mode=$1; shift
R=/root/jean/orbit/grand-locust/target/debug/orbit; G=${GO_BIN:-/tmp/d10/orbit-go}
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
since=$(date -u +%Y-%m-%dT%H:%M:%S.000Z); sleep 1
for side in rust go; do
  dir=/tmp/d10/seed-$side; rm -rf $dir; mkdir -p $dir
  bin=$R; [ $side = go ] && bin=$G
  env=(ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DEV_DEMO_GITHUB=1 ORBIT_DATABASE_PATH=$dir/orbit.sqlite
       ORBIT_ATTACHMENTS_PATH=$dir/att ORBIT_BACKUPS_PATH=$dir/bak)
  if [ $mode = pg ]; then
    psql -q postgres://orbit:orbit@127.0.0.1:15432/orbit -c "DROP DATABASE IF EXISTS go_d10_seed_$side" -c "CREATE DATABASE go_d10_seed_$side TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"
    env+=(ORBIT_DATABASE_URL=postgres://orbit:orbit@127.0.0.1:15432/go_d10_seed_$side)
  fi
  for run in 1 2; do  # the second run proves the seed is idempotent
    (cd $dir && env -i PATH=$PATH HOME=/tmp "${env[@]}" nice $bin "$@" >$dir/out$run 2>$dir/err$run; echo "exit $?" >>$dir/out$run)
  done
done
for run in 1 2; do diff /tmp/d10/seed-rust/out$run /tmp/d10/seed-go/out$run >/dev/null && echo "run $run: same output" || { echo "run $run output differs"; diff /tmp/d10/seed-rust/out$run /tmp/d10/seed-go/out$run; diff /tmp/d10/seed-rust/err$run /tmp/d10/seed-go/err$run | head; }; done
if [ $mode = pg ]; then a=pg:go_d10_seed_rust; b=pg:go_d10_seed_go; else a=/tmp/d10/seed-rust/orbit.sqlite; b=/tmp/d10/seed-go/orbit.sqlite; fi
${DIFFH:-/tmp/d10/diffh} dbdiff --since $since --config $(dirname "$0")/d10-seed-config.json $a $b
