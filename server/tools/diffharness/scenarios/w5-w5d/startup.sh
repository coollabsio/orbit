#!/bin/bash
# startup.sh: serve (timeout 6s) on bad setups; prints normalized output per case for rust and go
R=/root/jean/orbit/grand-locust/target/debug/orbit; G=/root/tmp-w5d/orbit-go-w5d
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
PGU=postgres://orbit:orbit@127.0.0.1:15432
D=/tmp/w5/d/su; rm -rf $D; mkdir -p $D
psql -q $PGU/postgres -c "DROP DATABASE IF EXISTS go_w5d_su_ok" -c "DROP DATABASE IF EXISTS go_w5d_su_bad" -c "DROP DATABASE IF EXISTS go_w5d_su_new" -c "DROP DATABASE IF EXISTS go_w5d_su_sum" -c "DROP DATABASE IF EXISTS go_w5d_su_dup" 2>/dev/null
mk() { psql -q $PGU/postgres -c "CREATE DATABASE $1 TEMPLATE template0 ENCODING 'UTF8' LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" 2>&1; }
mk go_w5d_su_ok; mk go_w5d_su_new; mk go_w5d_su_sum
psql -q $PGU/postgres -c "CREATE DATABASE go_w5d_su_bad TEMPLATE template0 ENCODING 'UTF8' LOCALE 'en_US.UTF-8'" 2>&1 | head -2 || true
psql -q $PGU/postgres -c "CREATE DATABASE go_w5d_su_bad TEMPLATE template0 ENCODING 'UTF8'" 2>&1 | head -2
# migrate each good db with rust once
for db in new sum; do env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_$db $R migrate run >/dev/null 2>&1; done
psql -q $PGU/go_w5d_su_new -c "INSERT INTO schema_migrations (version, checksum, applied_at, app_version) VALUES (29999999999999, 'abc', 1, '9.9.9')"
psql -q $PGU/go_w5d_su_sum -c "UPDATE schema_migrations SET checksum='deadbeef' WHERE version=(SELECT min(version) FROM schema_migrations)"
# sqlite equivalents
for kind in new sum ok; do
  f=$D/$kind.sqlite
  [ $kind != ok ] && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$f ORBIT_ATTACHMENTS_PATH=$D/att ORBIT_BACKUPS_PATH=$D/bak $R migrate run >/dev/null 2>&1
done
sqlite3 $D/new.sqlite "INSERT INTO schema_migrations (version, checksum, applied_at, app_version) VALUES (29999999999999, 'abc', 1, '9.9.9')"
sqlite3 $D/sum.sqlite "UPDATE schema_migrations SET checksum='deadbeef' WHERE version=(SELECT min(version) FROM schema_migrations)"
echo garbage >$D/garbage.sqlite
mkdir -p $D/ro; chmod 555 $D/ro
case_() { # name, args..., env in $E
  name=$1; shift
  for side in rust go; do
    bin=$R; [ $side = go ] && bin=$G
    cp -f $D/new.sqlite $D/new-$side.sqlite 2>/dev/null; cp -f $D/sum.sqlite $D/sum-$side.sqlite; cp -f $D/garbage.sqlite $D/garbage-$side.sqlite
    o=$(cd $D && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=development ORBIT_PUBLIC_ORIGIN=http://127.0.0.1:25301 ORBIT_PORT=25301 ORBIT_UPDATE_CHECK=false ORBIT_DATABASE_PATH=$D/s-$side.sqlite ORBIT_ATTACHMENTS_PATH=$D/att-$side ORBIT_BACKUPS_PATH=$D/bak-$side ${E//@SIDE@/$side} timeout 6 nice $bin "$@" </dev/null 2>&1; echo "exit $?")
    o=$(echo "$o" | sed -E "s#$D#<dir>#g; s/line [0-9]+$/line N/; s/-$side/-X/g; s/^[^ ]* *(INFO|WARN|DEBUG)[^\n]*//I; s/\x1b\[[0-9;]*m//g" | grep -vE '^$|^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9:.]+Z +(INFO|WARN|DEBUG)|^Initial setup URL')
    echo "$o" >$D/out-$side
  done
  if diff -q $D/out-rust $D/out-go >/dev/null; then echo "same: $name ($(tail -1 $D/out-rust), $(head -1 $D/out-rust | cut -c1-90))"; else echo "### DIFF: $name"; diff $D/out-rust $D/out-go | head -20; fi
}
E="" case_ "no app key sqlite dev" serve
E="ORBIT_APP_KEY=$KEY" case_ "ok sqlite dev" serve
E="ORBIT_APP_KEY=$KEY ORBIT_PORT=bad" case_ "bad port" serve
E="ORBIT_APP_KEY=$KEY" case_ "bad listen" serve --listen nope
E="ORBIT_APP_KEY=$KEY ORBIT_PUBLIC_ORIGIN=notaurl" case_ "bad origin env" serve
E="ORBIT_APP_KEY=$KEY" case_ "bad origin flag" serve --origin notaurl
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$D/new-@SIDE@.sqlite" case_ "newer schema sqlite" serve
for side in x; do :; done
E="ORBIT_APP_KEY=$KEY" case_ "app key bad" serve
E="ORBIT_APP_KEY=short" case_ "app key short" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=/nonexistent/dir/x.sqlite" case_ "db path nonexistent dir" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$D/ro/x.sqlite" case_ "db path readonly dir" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$D/garbage.sqlite" case_ "db garbage file" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ATTACHMENTS_PATH=/proc/x/att" case_ "attachments path bad" serve
E="ORBIT_APP_KEY=$KEY ORBIT_BACKUPS_PATH=/proc/x/bak" case_ "backups path bad" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok" case_ "pg ok" serve
E="ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok" case_ "pg no app key" serve
E="ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok" case_ "pg no app key migrate" migrate run
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_bad" case_ "pg non C.UTF-8 db serve" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_bad" case_ "pg non C.UTF-8 db migrate status" migrate status
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_new" case_ "pg newer schema serve" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_new" case_ "pg newer schema migrate status" migrate status
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_new" case_ "pg newer schema migrate run" migrate run
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_sum" case_ "pg checksum serve" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_sum" case_ "pg checksum status" migrate status
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_sum" case_ "pg checksum run" migrate run
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=postgres://orbit:wrong@127.0.0.1:15432/go_w5d_su_ok" case_ "pg wrong password" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=postgres://orbit:orbit@127.0.0.1:15439/x" case_ "pg refused" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=postgres://orbit:orbit@127.0.0.1:15432/nodb_w5d" case_ "pg missing db" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=postgres://orbit:orbit@nonexistent.invalid:15432/x" case_ "pg dns fail" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=mysql://x" case_ "db url scheme" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok ORBIT_DATABASE_MAX_CONNECTIONS=0" case_ "pg max conn 0" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok ORBIT_DATABASE_PATH=$D/x.sqlite" case_ "both pg and sqlite" serve
E="ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$D/sum-@SIDE@.sqlite" case_ "sqlite checksum" serve
E="ORBIT_APP_KEY=$KEY" case_ "migrate status fresh" migrate status
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=production" case_ "production no proxies" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=production ORBIT_TRUSTED_PROXIES=127.0.0.1/32" case_ "production http origin" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=staging" case_ "bad env" serve
E="ORBIT_APP_KEY=$KEY ORBIT_METRICS_LISTEN=bad" case_ "bad metrics" serve
E="ORBIT_APP_KEY=$KEY ORBIT_METRICS_LISTEN=0.0.0.0:25302" case_ "metrics wide" serve
E="ORBIT_APP_KEY=$KEY ORBIT_PORT=1" case_ "port 1 privileged" serve
E="ORBIT_APP_KEY=$KEY ORBIT_MAIL_ENABLED=true ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_SMTP_PORT=25303 ORBIT_MAIL_SMTP_BIND=127.0.0.1" case_ "mail enabled" serve
E="ORBIT_APP_KEY=$KEY ORBIT_MAIL_ENABLED=true ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_SMTP_PORT=25301" case_ "mail port clash" serve
E="ORBIT_APP_KEY=$KEY ORBIT_MAIL_ENABLED=true ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_SMTP_PORT=bad" case_ "mail port bad" serve
E="ORBIT_APP_KEY=$KEY ORBIT_MAIL_ENABLED=true ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_TLS_CERT=/nonexistent ORBIT_MAIL_TLS_KEY=/nonexistent" case_ "mail tls missing files" serve
E="ORBIT_APP_KEY=$KEY ORBIT_MAIL_ENABLED=true ORBIT_MAIL_RELAY_CIDRS=127.0.0.1/32 ORBIT_MAIL_SMTP_PORT=25303 ORBIT_MAIL_TLS_CERT=/etc/hostname ORBIT_MAIL_TLS_KEY=/etc/hostname" case_ "mail tls garbage" serve
E="ORBIT_APP_KEY=$KEY ORBIT_S3_ENDPOINT=http://127.0.0.1:25309 ORBIT_S3_BUCKET=bucket1 ORBIT_S3_ACCESS_KEY_ID=k ORBIT_S3_SECRET_ACCESS_KEY=s" case_ "s3 unreachable" serve
E="ORBIT_APP_KEY=$KEY ORBIT_S3_ENDPOINT=http://127.0.0.1:25309" case_ "s3 partial" serve
E="ORBIT_APP_KEY=$KEY ORBIT_SHUTDOWN_DELAY_SECONDS=x" case_ "shutdown delay bad" serve
E="ORBIT_APP_KEY=$KEY ORBIT_JOBS_CONCURRENCY=0" case_ "jobs conc 0" serve
E="ORBIT_APP_KEY=$KEY ORBIT_APP_KEY_FILE=/nonexistent" case_ "app key file missing" serve
E="ORBIT_APP_KEY_FILE=/etc/hostname" case_ "app key file bad content" serve
E="ORBIT_APP_KEY=$KEY ORBIT_APP_KEY_FILE=/etc/hostname" case_ "app key both" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=production ORBIT_PUBLIC_ORIGIN=https://o.example ORBIT_TRUSTED_PROXIES=127.0.0.1/32" case_ "production ok" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=production ORBIT_PUBLIC_ORIGIN=https://o.example ORBIT_TRUSTED_PROXIES=127.0.0.1/32 ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok" case_ "production pg ok" serve
E="ORBIT_APP_KEY=$KEY ORBIT_ENV=production ORBIT_PUBLIC_ORIGIN=https://o.example ORBIT_TRUSTED_PROXIES=127.0.0.1/32 ORBIT_DATABASE_URL=$PGU/go_w5d_su_ok ORBIT_PORT=1" case_ "production port 1" serve
psql -q $PGU/postgres -c "DROP DATABASE IF EXISTS go_w5d_su_bad" -c "DROP DATABASE IF EXISTS go_w5d_su_ok" -c "DROP DATABASE IF EXISTS go_w5d_su_new" -c "DROP DATABASE IF EXISTS go_w5d_su_sum" 2>/dev/null
