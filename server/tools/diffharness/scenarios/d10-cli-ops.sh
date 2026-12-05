#!/bin/bash
# d10-cli-ops.sh: runs the operations commands of D10 with Rust and with Go, each on its own copy of one seeded
# SQLite database, and compares stdout, stderr and the exit code. Needs /tmp/d10/seed-rust/orbit.sqlite
# (d10-seed-compare.sh sqlite migrate run --seed).
R=${RUST_BIN:-/root/jean/orbit/grand-locust/target/debug/orbit}; G=${GO_BIN:-/tmp/d10/orbit-go}
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
base=/tmp/d10/seed-rust/orbit.sqlite; fails=0; n=0
run_case() { # name, env overrides (space separated), sql to plant before, args…
  local name=$1 extra=$2 sql=$3; shift 3; n=$((n+1))
  for side in rust go; do
    dir=/tmp/d10/ops-$side; rm -rf $dir; mkdir -p $dir/att/photos; sqlite3 $base ".backup $dir/orbit.sqlite"
    [ -n "$sql" ] && sqlite3 $dir/orbit.sqlite "$sql"
    bin=$R; [ $side = go ] && bin=$G
    holder=""; if [[ "$extra" == *HOLD_LOCK=1* ]]; then flock $dir/orbit.sqlite.lock sleep 10 & holder=$!; sleep 0.3; fi
    (cd $dir && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$dir/orbit.sqlite \
      ORBIT_ATTACHMENTS_PATH=$dir/att ORBIT_BACKUPS_PATH=$dir/bak $extra $bin "$@" </dev/null >$dir/out 2>$dir/err; echo "exit $?" >>$dir/out)
    [ -n "$holder" ] && { kill $holder; wait $holder 2>/dev/null; }
    sed -i "s#/tmp/d10/ops-$side#<dir>#g" $dir/out $dir/err
    sqlite3 $dir/orbit.sqlite "select action, outcome, request_id, metadata_json from audit_events order by rowid desc limit 1; select count(*) from users; select files_s3_bucket from instance_settings" >$dir/db 2>&1
    (cd $dir && ls att) >$dir/files 2>&1
  done
  if cmp -s /tmp/d10/ops-rust/out /tmp/d10/ops-go/out && cmp -s /tmp/d10/ops-rust/err /tmp/d10/ops-go/err &&
     cmp -s /tmp/d10/ops-rust/db /tmp/d10/ops-go/db && cmp -s /tmp/d10/ops-rust/files /tmp/d10/ops-go/files; then
    echo "same: $name"
  else
    fails=$((fails+1)); echo "### DIFF: $name"
    for f in out err db files; do diff /tmp/d10/ops-rust/$f /tmp/d10/ops-go/$f | head -8; done
  fi
}
run_case "config check" "" "" config check
run_case "config check warnings" "ORBIT_TRUSTED_PROXIES=0.0.0.0/0" "" config check
run_case "config show" "ORBIT_S3_ENDPOINT=https://s3.example.com/ ORBIT_S3_BUCKET=b ORBIT_S3_ACCESS_KEY_ID=k ORBIT_S3_SECRET_ACCESS_KEY=s ORBIT_SMTP_HOST=mail.example.com ORBIT_SMTP_FROM=a@example.com ORBIT_METRICS_LISTEN=127.0.0.1:9100 ORBIT_FRAME_ORIGINS=https://a.example,https://b.example" "" config show
run_case "config show minimal" "" "" config show
run_case "config bad env" "ORBIT_PORT=x" "" config check
run_case "seed again" "" "" seed
run_case "seed production" "ORBIT_ENV=production ORBIT_PUBLIC_ORIGIN=https://o.example" "" seed
run_case "db-reset without yes" "" "" db-reset
run_case "db-reset" "" "" db-reset --yes
run_case "migrate run --reset without yes" "" "" migrate run --reset
run_case "migrate run --reset --yes" "" "" migrate run --reset --yes
run_case "migrate run --reset --seed --yes" "" "" migrate run --reset --seed --yes
run_case "db-reset unsafe attachments" "ORBIT_ATTACHMENTS_PATH=." "" db-reset --yes
run_case "forget-bucket without yes" "" "" attachments forget-bucket
run_case "forget-bucket nothing" "" "" attachments forget-bucket --yes
run_case "forget-bucket recorded" "" "UPDATE instance_settings SET files_s3_endpoint='https://s3.example.com', files_s3_bucket='old', files_s3_prefix='p/'" attachments forget-bucket --yes
run_case "compress dry run" "" "" attachments compress --dry-run
run_case "compress" "" "" attachments compress
run_case "db shell" "" "" db
run_case "db shell no sqlite3" "PATH=/nonexistent" "" db
run_case "compress while running" "HOLD_LOCK=1" "" attachments compress
run_case "db-reset while running" "HOLD_LOCK=1" "" db-reset --yes
run_case "seed while running" "HOLD_LOCK=1" "" seed
echo "$n cases, $fails differ"
