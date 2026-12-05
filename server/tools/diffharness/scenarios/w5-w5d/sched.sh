#!/bin/bash
# sched.sh <sqlite|pg> : fresh seeded DB per side, start server 6s, dump schedules and jobs
m=$1; D=/tmp/w5/d; KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=; PGU=postgres://orbit:orbit@127.0.0.1:15432
for side in rust go; do
  port=25332; bin=/root/jean/orbit/grand-locust/target/debug/orbit; [ $side = go ] && { port=25333; bin=/root/tmp-w5d/orbit-go-w5d; }
  d=$D/jb/sched-$m-$side; rm -rf $d; mkdir -p $d
  env=(ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_PUBLIC_ORIGIN=http://127.0.0.1:$port ORBIT_ATTACHMENTS_PATH=$d/att ORBIT_BACKUPS_PATH=$d/bak ORBIT_UPDATE_CHECK=false)
  if [ $m = pg ]; then
    psql -q $PGU/postgres -c "DROP DATABASE IF EXISTS go_w5d_sched_$side" -c "CREATE DATABASE go_w5d_sched_$side TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" 2>/dev/null
    env+=(ORBIT_DATABASE_URL=$PGU/go_w5d_sched_$side)
  else env+=(ORBIT_DATABASE_PATH=$d/o.sqlite); fi
  env -i PATH=$PATH HOME=/tmp "${env[@]}" /root/jean/orbit/grand-locust/target/debug/orbit migrate run --seed >/dev/null 2>&1
  (cd $d && env -i PATH=$PATH HOME=/tmp "${env[@]}" setsid nohup $bin serve --listen 127.0.0.1:$port >$d/log 2>&1 &)
  for i in $(seq 40); do curl -sf http://127.0.0.1:$port/health/ready >/dev/null && break; sleep 0.5; done
  sleep 6
  kill $(ss -ltnp | grep ":$port " | grep -oP 'pid=\K[0-9]+'); sleep 2
  q="select job_kind, workspace_id, payload_json, schedule, catch_up_mode, consecutive_failures, enabled, (next_run_at - last_materialized_at)/10000, (last_materialized_at is not null) from schedules order by job_kind"
  q2="select kind, state, priority, attempt_count, max_attempts, case when kind = 'mail.ingest' then '{}' else payload_json end, coalesce(last_error,''), incident_hold, (schedule_id is not null) from jobs order by kind, scheduled_for"
  if [ $m = pg ]; then psql -At $PGU/go_w5d_sched_$side -c "$q" >$D/jb/sched-$m-$side.sch; psql -At $PGU/go_w5d_sched_$side -c "$q2" >$D/jb/sched-$m-$side.jobs
  else sqlite3 $d/o.sqlite "$q" >$D/jb/sched-$m-$side.sch; sqlite3 $d/o.sqlite "$q2" >$D/jb/sched-$m-$side.jobs; fi
done
echo "== schedules"; diff $D/jb/sched-$m-rust.sch $D/jb/sched-$m-go.sch && echo same; wc -l $D/jb/sched-$m-rust.sch | cut -d' ' -f1
echo "== jobs"; diff $D/jb/sched-$m-rust.jobs $D/jb/sched-$m-go.jobs && echo same; wc -l $D/jb/sched-$m-rust.jobs | cut -d' ' -f1
