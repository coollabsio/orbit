#!/bin/bash
# cfgmatrix.sh <outdir>: config check/show with each var set to bad values, both bins
R=/root/jean/orbit/grand-locust/target/debug/orbit; G=/root/tmp-w5d/orbit-go-w5d
KEY=AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=
out=$1; mkdir -p $out; : >$out/rust.txt; : >$out/go.txt
vars=$(grep -rhoE '"ORBIT_[A-Z0-9_]+"' /root/jean/orbit/grand-locust/apps/server /root/jean/orbit/grand-locust/crates --include=*.rs | sort -u | tr -d '"' | grep -v 'ORBIT_TEST_\|ORBIT_DEV_$\|RATE_LIMIT_$\|ORBIT_POTR\|RATE_LIMIT_UNKNOWN')
vals=("x" "" "-1" "0" "1.5" "99999999999999999999" "yes" "TRUE" "1" "not a url" "http://" "ftp://x.test" "https://a.test/path/" "127.0.0.1" "[::1]:80" "0.0.0.0/0" "10.0.0.0/8,bad" "a,,b" " " "/nonexistent/path")
one() { # bin label var val mode
  bin=$1; label=$2; var=$3; val=$4; mode=$5
  d=/tmp/w5/d/cm-$label; mkdir -p $d
  o=$(cd $d && env -i PATH=$PATH HOME=/tmp ORBIT_ENV=$mode ORBIT_PUBLIC_ORIGIN=https://o.example ORBIT_TRUSTED_PROXIES=127.0.0.1/32 ORBIT_APP_KEY=$KEY ORBIT_DATABASE_PATH=$d/o.sqlite ORBIT_ATTACHMENTS_PATH=$d/att ORBIT_BACKUPS_PATH=$d/bak "$var=$val" $bin config show 2>&1; echo "exit $?")
  o=$(echo "$o" | sed "s#$d#<dir>#g")
  printf '### %s=%q %s\n%s\n' "$var" "$val" "$mode" "$o"
}
for mode in production; do for v in $vars; do for val in "${vals[@]}"; do
  one $R rust "$v" "$val" $mode >>$out/rust.txt; one $G go "$v" "$val" $mode >>$out/go.txt
done; done; done
diff $out/rust.txt $out/go.txt > $out/diff.txt; echo "lines diff: $(wc -l <$out/diff.txt)"
