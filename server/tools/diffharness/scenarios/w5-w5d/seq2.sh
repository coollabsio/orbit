#!/bin/bash
# seq2.sh <sqlite|pg> <side> <out>: CLI edge states
mode=$1; side=$2; out=$3
R=/root/jean/orbit/grand-locust/target/debug/orbit; G=/root/tmp-w5d/orbit-go-w5d
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
dir=/tmp/w5/d/seq2-$mode-$side; rm -rf $dir; mkdir -p $dir
bin=$R; [ $side = go ] && bin=$G
env=(ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$dir/orbit.sqlite ORBIT_ATTACHMENTS_PATH=$dir/att ORBIT_BACKUPS_PATH=$dir/bak ORBIT_UPDATE_CHECK=false)
if [ $mode = pg ]; then
  PGU=postgres://orbit:orbit@127.0.0.1:15432
  psql -q $PGU/postgres -c "DROP DATABASE IF EXISTS go_w5d_seq2_$side" -c "CREATE DATABASE go_w5d_seq2_$side TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" 2>/dev/null
  env+=(ORBIT_DATABASE_URL=$PGU/go_w5d_seq2_$side)
  sql() { psql -q $PGU/go_w5d_seq2_$side -c "$1" 2>&1; }
else sql() { sqlite3 $dir/orbit.sqlite "$1" 2>&1; }; fi
: >$out
run() { echo "\$ orbit $*" >>$out; (cd $dir && env -i PATH=$PATH HOME=/tmp "${env[@]}" $EXTRA nice $bin "$@" </dev/null >$dir/o 2>$dir/e; echo "exit $?" >$dir/x); echo "--stdout" >>$out; cat $dir/o >>$out; echo "--stderr" >>$out; cat $dir/e >>$out; cat $dir/x >>$out; }
now=$(( $(date +%s) * 1000 ))
run setup-token init
run setup-token init
run setup-token rotate
run setup-token rotate --origin https://app.example.com/
run setup-token rotate --origin https://app.example.com/sub
run setup-token rotate --origin ftp://x
run setup-token rotate --origin ''
run migrate run --seed
run setup-token init
run setup-token rotate
run recovery-link --email test@example.com
run recovery-link --email TEST@example.com --origin https://app.example.com/
run recovery-link --email ' test@example.com'
run recovery-link --email ''
run recovery-link --email member@example.com --origin http://x
sql "UPDATE users SET suspended_at = $now WHERE email = 'member@example.com'" >/dev/null
run recovery-link --email member@example.com
run root show
run root set --email member@example.com
run root show
run root set --email member@example.com
run root set --email test@example.com
run root show
sql "SELECT email, suspended_at IS NULL, installation_admin, is_root FROM users ORDER BY email" >>$out 2>&1 || true
run backup create
B1=$(head -1 $dir/o)
run backup verify $B1
run backup verify ../$B1
run backup verify ''
run backup list
run backup list --pre-migration
f=$(ls $dir/bak/* 2>/dev/null | head -1); echo "backup files: $(ls $dir/bak | sed -E 's/[0-9a-f]{8}-[0-9a-f-]{27}/<id>/g' | tr '\n' ' ')" >>$out
for p in $dir/bak/*; do [ -f "$p" ] && cp "$p" $dir/good.bak; done
run backup create
B2=$(head -1 $dir/o)
for p in $dir/bak/*$B2*; do [ -f "$p" ] && { head -c 100 "$p" > $dir/trunc.bak; cp $dir/trunc.bak "$p"; }; done
run backup verify $B2
run backup restore $B2
run backup restore $B2 --no-safety-backup
run backup list
run backup restore $B1 --no-safety-backup
sql "SELECT count(*) FROM users" >>$out 2>&1
run backup restore $B1
run backup list
run attachments compress
run attachments compress --dry-run
run attachments forget-bucket --yes
sql "UPDATE instance_settings SET files_s3_endpoint='https://s3.example.com', files_s3_bucket='old', files_s3_prefix='p/'" >/dev/null
run attachments forget-bucket --yes
run attachments forget-bucket --yes
run config check
EXTRA="ORBIT_TRUSTED_PROXIES=0.0.0.0/0" run config check
EXTRA="ORBIT_ENV=production ORBIT_PUBLIC_ORIGIN=http://x.example" run config check
run db --help
run migrate status extra
run seed
run db-reset --yes
run root show
run recovery-link --email test@example.com
