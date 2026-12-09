#!/bin/bash
# Usage: cli-compare.sh <rust-bin> <go-bin> <args-file>: runs each line of args on both and diffs stdout, stderr, exit.
R=$1; G=$2; fails=0; n=0
while IFS= read -r line; do
  n=$((n+1)); read -ra a <<<"$line"
  ro=$(env -i PATH=$PATH HOME=/tmp "$R" "${a[@]}" 2>${TMPDIR:-/tmp}/d10-cli-re); rc=$?
  go=$(env -i PATH=$PATH HOME=/tmp "$G" "${a[@]}" 2>${TMPDIR:-/tmp}/d10-cli-ge); gc=$?
  if [[ "$ro" != "$go" || "$rc" != "$gc" ]] || ! cmp -s ${TMPDIR:-/tmp}/d10-cli-re ${TMPDIR:-/tmp}/d10-cli-ge; then
    fails=$((fails+1)); echo "### DIFF [$line] exit rust=$rc go=$gc"
    diff <(echo "$ro"; cat ${TMPDIR:-/tmp}/d10-cli-re) <(echo "$go"; cat ${TMPDIR:-/tmp}/d10-cli-ge) | head -20
  fi
done <"$3"
echo "$n cases, $fails differ"
