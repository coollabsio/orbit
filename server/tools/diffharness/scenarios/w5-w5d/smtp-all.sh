#!/bin/bash
D=/tmp/w5/d
for mode in "$@"; do
  $D/smtpup.sh $mode 1
  since=$(date -u +%Y-%m-%dT%H:%M:%S.000Z)
  python3 $D/smtp_probe.py 25322 >$D/smtp-rust-$mode.txt 2>&1 &
  python3 $D/smtp_probe.py 25323 >$D/smtp-go-$mode.txt 2>&1 &
  wait
  sleep 15
  for p in 25322 25323; do kill $(ss -ltnp | grep ":$p " | grep -oP 'pid=\K[0-9]+'); done
  sleep 3
  echo "== $mode transcripts"; diff $D/smtp-rust-$mode.txt $D/smtp-go-$mode.txt
  echo "== $mode db"; /tmp/w5/diffh-w5d dbdiff --since $since --config /root/jean/orbit/grand-locust/server/tools/diffharness/scenarios/d10-seed-config.json $D/smtp/rust/o.sqlite $D/smtp/go/o.sqlite 2>&1 | cut -c1-600
  cp $D/smtp/rust/o.sqlite $D/smtp-db-rust-$mode.sqlite; cp $D/smtp/go/o.sqlite $D/smtp-db-go-$mode.sqlite
done
