#!/bin/bash
# smtpup.sh MODE [TLS=1] : start rust (api 25312, smtp 25322) and go (api 25313, smtp 25323) on copies of wsb/base.sqlite
D=/tmp/w5/d; KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=; MODE=$1; TLS=${2:-1}
: >$D/smtp/pids
for side in rust go; do
  api=25312; smtp=25322; bin=/root/jean/orbit/grand-locust/target/debug/orbit; [ $side = go ] && { api=25313; smtp=25323; bin=/root/tmp-w5d/orbit-go-w5d; }
  d=$D/smtp/$side; rm -rf $d; mkdir -p $d; sqlite3 $D/wsb/base.sqlite ".backup $d/o.sqlite"
  extra=(); [ "$TLS" = 1 ] && extra=(ORBIT_MAIL_TLS_CERT=$D/smtp/cert.pem ORBIT_MAIL_TLS_KEY=$D/smtp/key.pem)
  case $MODE in
    direct) extra+=(ORBIT_MAIL_MODE=direct);;
    relay) extra+=(ORBIT_MAIL_MODE=relay ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_RELAY_AUTHSERV_ID=relay.orbit.test);;
    notrelay) extra+=(ORBIT_MAIL_MODE=relay ORBIT_MAIL_RELAY_CIDRS=10.0.0.0/8 ORBIT_MAIL_RELAY_AUTHSERV_ID=relay.orbit.test);;
  esac
  (cd $d && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_PUBLIC_ORIGIN=http://127.0.0.1:$api ORBIT_DATABASE_PATH=$d/o.sqlite ORBIT_ATTACHMENTS_PATH=$d/att ORBIT_BACKUPS_PATH=$d/bak ORBIT_UPDATE_CHECK=false ORBIT_MAIL_ENABLED=true ORBIT_MAIL_SMTP_BIND=127.0.0.1 ORBIT_MAIL_SMTP_PORT=$smtp ORBIT_MAIL_HOSTNAME=mx.orbit.test ORBIT_MAIL_MAX_MESSAGE_BYTES=1048576 "${extra[@]}" setsid nohup $bin serve --listen 127.0.0.1:$api >$d/log 2>&1 & )
done
for p in 25312 25313; do for i in $(seq 40); do curl -sf http://127.0.0.1:$p/health/ready >/dev/null && break; sleep 0.5; done; done
for p in 25322 25323; do ss -ltn | grep -q ":$p " && echo "smtp $p up" || echo "smtp $p DOWN"; done
