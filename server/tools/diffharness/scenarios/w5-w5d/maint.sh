#!/bin/bash
# maint.sh <sqlite|pg>: both servers start on the shifted DB; every schedule is due; wait; dump counts
m=$1; D=/tmp/w5/d; KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=; PGU=postgres://orbit:orbit@127.0.0.1:15432
for side in rust go; do
  port=25334; bin=/root/jean/orbit/grand-locust/target/debug/orbit; [ $side = go ] && { port=25335; bin=/root/tmp-w5d/orbit-go-w5d; }
  d=$D/jb/maint-$m-$side; rm -rf $d; mkdir -p $d/att
  cp -r $D/jb/plant/att/. $d/att/ 2>/dev/null
  env=(ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_PUBLIC_ORIGIN=http://127.0.0.1:$port ORBIT_ATTACHMENTS_PATH=$d/att ORBIT_BACKUPS_PATH=$d/bak ORBIT_UPDATE_CHECK=false)
  if [ $m = pg ]; then
    psql -q $PGU/postgres -c "DROP DATABASE IF EXISTS go_w5d_maint_$side" -c "CREATE DATABASE go_w5d_maint_$side TEMPLATE go_w5d_shifted" 2>/dev/null
    env+=(ORBIT_DATABASE_URL=$PGU/go_w5d_maint_$side)
  else sqlite3 $D/jb/${SHIFTED:-shifted}.sqlite ".backup $d/o.sqlite"; env+=(ORBIT_DATABASE_PATH=$d/o.sqlite); fi
  (cd $d && env -i PATH=$PATH HOME=/tmp "${env[@]}" setsid nohup $bin serve --listen 127.0.0.1:$port >$d/log 2>&1 &)
  for i in $(seq 40); do curl -sf http://127.0.0.1:$port/health/ready >/dev/null && break; sleep 0.5; done
  sleep ${WAIT:-25}
  kill $(ss -ltnp | grep ":$port " | grep -oP 'pid=\K[0-9]+'); sleep 3
  (cd $d; find att -type f | sort | sed 's#[0-9a-f]\{8\}-[0-9a-f-]*#<id>#g' | sort | uniq -c > $D/jb/maint-$m-$side.files)
done
