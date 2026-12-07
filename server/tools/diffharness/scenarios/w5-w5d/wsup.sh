#!/bin/bash
# wsup.sh: start rust on 25310 and go on 25311 on copies of wsb/base.sqlite; pids in wsb/pids
D=/tmp/w5/d; KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
: >$D/wsb/pids
for side in rust go; do
  port=25310; bin=/root/jean/orbit/grand-locust/target/debug/orbit; [ $side = go ] && { port=25311; bin=/root/tmp-w5d/orbit-go-w5d; }
  d=$D/wsb/$side; rm -rf $d; mkdir -p $d; sqlite3 $D/wsb/base.sqlite ".backup $d/o.sqlite"
  (cd $d && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_PUBLIC_ORIGIN=http://127.0.0.1:$port ORBIT_DATABASE_PATH=$d/o.sqlite ORBIT_ATTACHMENTS_PATH=$d/att ORBIT_BACKUPS_PATH=$d/bak ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=100000 ORBIT_RATE_LIMIT_AUTHENTICATION_PER_MINUTE=100000 ORBIT_UPDATE_CHECK=false setsid nohup $bin serve --listen 127.0.0.1:$port >$d/log 2>&1 & echo $! >>$D/wsb/pids)
done
for p in 25310 25311; do for i in $(seq 30); do curl -sf http://127.0.0.1:$p/health/ready >/dev/null && break; sleep 0.5; done; done
cat $D/wsb/pids
