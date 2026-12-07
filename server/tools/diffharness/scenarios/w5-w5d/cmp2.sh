#!/bin/bash
m=$1; D=/tmp/w5/d
for s in rust go; do $D/seq2.sh $m $s $D/s2-$m-$s.txt >/dev/null 2>&1; done
diff <($D/norm.sh $D/s2-$m-rust.txt | grep -v 'sqlx::postgres::notice\|slow statement') <($D/norm.sh $D/s2-$m-go.txt) | head -${3:-60}
