#!/bin/bash
# usage: seq.sh <sqlite|pg> <side rust|go> <outfile> ; runs a CLI sequence on a fresh DB
mode=$1; side=$2; out=$3
R=/root/jean/orbit/grand-locust/target/debug/orbit; G=/root/tmp-w5d/orbit-go-w5d
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
dir=/tmp/w5/d/seq-$mode-$side; rm -rf $dir; mkdir -p $dir
bin=$R; [ $side = go ] && bin=$G
env=(ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DEV_DEMO_GITHUB=1 ORBIT_DATABASE_PATH=$dir/orbit.sqlite ORBIT_ATTACHMENTS_PATH=$dir/att ORBIT_BACKUPS_PATH=$dir/bak ORBIT_UPDATE_CHECK=false)
if [ $mode = pg ]; then
  psql -q postgres://orbit:orbit@127.0.0.1:15432/postgres -c "DROP DATABASE IF EXISTS go_w5d_seq_$side" -c "CREATE DATABASE go_w5d_seq_$side TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'"
  env+=(ORBIT_DATABASE_URL=postgres://orbit:orbit@127.0.0.1:15432/go_w5d_seq_$side)
fi
: >$out
run() { echo "\$ orbit $*" >>$out; (cd $dir && env -i PATH=$PATH HOME=/tmp "${env[@]}" $EXTRA nice $bin "$@" </dev/null >$dir/o 2>$dir/e; echo "exit $?" >$dir/x); echo "--stdout" >>$out; cat $dir/o >>$out; echo "--stderr" >>$out; cat $dir/e >>$out; cat $dir/x >>$out; }
run migrate status
run healthcheck
run config check
run setup-token init
run root show
run migrate run
run migrate status
run migrate run
run setup-token init --origin http://x.test
run setup-token rotate
run setup-token rotate --origin bad
run root show
run root set --email nobody@example.com
run recovery-link --email nobody@example.com
run backup list
run backup create
run backup list
run backup list --pre-migration
run seed
run root show
run root set --email test@example.com
run root show
run root set --email TEST@example.com
run recovery-link --email test@example.com
run recovery-link --email test@example.com --origin https://o.example
run recovery-link --email member@example.com --origin bad
run setup-token init
run setup-token rotate
run backup create
BID=$(head -1 $dir/o)
run backup list
run backup verify $BID
run backup verify nonexistent
run backup restore $BID --no-safety-backup
run backup list
run root show
run backup restore $BID
run backup list
run backup create
run backup restore nonexistent --no-safety-backup
run backup restore nonexistent
run openapi --output $dir/openapi.json
cmp $dir/openapi.json packages/api/src/generated/openapi.json 2>&1 >>$out && echo "openapi identical" >>$out
run attachments compress --dry-run
run attachments forget-bucket
run attachments forget-bucket --yes
run config show
if [ -n "$TAIL" ]; then
run db-reset
run db-reset --yes
run migrate status
run seed
run migrate run --reset --seed --yes
fi
