#!/bin/bash
# cmp.sh <sqlite|pg>: runs seq.sh on both sides, diffs the normalized transcripts, then dbdiff
m=$1; D=/tmp/w5/d
since=$(date -u +%Y-%m-%dT%H:%M:%S.000Z); sleep 1
for s in rust go; do $D/seq.sh $m $s $D/$m-$s.txt >/dev/null 2>&1; done
diff <($D/norm.sh $D/$m-rust.txt | grep -v 'sqlx::postgres::notice') <($D/norm.sh $D/$m-go.txt) | grep -v '^[<>] <uuid>.[0-9]\{13\}\|^---$\|^[0-9,]*c[0-9,]*$' && echo "TRANSCRIPT DIFFS ABOVE" || echo "transcripts same"
if [ $m = pg ]; then a=pg:go_w5d_seq_rust; b=pg:go_w5d_seq_go; else a=$D/seq-sqlite-rust/orbit.sqlite; b=$D/seq-sqlite-go/orbit.sqlite; fi
/tmp/w5/diffh-w5d dbdiff --since $since --config /root/jean/orbit/grand-locust/server/tools/diffharness/scenarios/d10-seed-config.json $a $b
