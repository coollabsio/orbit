#!/usr/bin/env bash
# Prepares a replay of d1b-billing.json (Orbit Cloud billing: routes, read-only guard, trial limits, Stripe webhook).
#
#   d1b-billing-prep.sh sqlite    # /tmp/d1b/base.sqlite from data/orbit.sqlite (dev seed)
#   d1b-billing-prep.sh pg        # Postgres template go_d1b_bill_tpl (Rust migrate + seed)
#   d1b-billing-prep.sh bins      # /tmp/d1b/rust-orbit and /tmp/d1b/go-orbit (see below)
#   d1b-billing-prep.sh env       # the ORBIT_* exports of Orbit Cloud billing; eval it before the replay
#   d1b-billing-prep.sh sign      # the --var flags of the webhook signatures; valid for 5 minutes
#
# sqlite and pg print the --var flags of the base. Replay:
#
#   eval "$(d1b-billing-prep.sh env)"
#   diffh replay --a-bin /tmp/d1b/rust-orbit --b-bin /tmp/d1b/go-orbit --snapshot /tmp/d1b/base.sqlite \
#     $(d1b-billing-prep.sh sqlite) $(d1b-billing-prep.sh sign) d1b-billing.json
#
# Stripe: the Rust server always calls https://api.stripe.com and checks its certificate against built-in roots,
# so neither server can be pointed at a fake Stripe. The bins wrappers set HTTPS_PROXY to a closed local port
# (24206), so every Stripe call fails at once and the same way on both sides ("error sending request"): checkout
# and portal replay their 502 paths, GET billing shows the fallback plans, and the sync jobs fail and wait.
#
# Users: bown (owner of the three billing workspaces, trial started a day ago), bmem (member; no trial of its own,
# but its mailbox had one: used_trials), bgst (guest), bout (no workspace, no trial), dev (test@example.com, owner
# of the exempt dev workspace). Workspaces: wt (trial, no customer; 2 members = the ORBIT_TRIAL_MEMBERS limit),
# wr (trial over, cancelled subscription: read-only), wp (active subscription that ends at the period end).
set -euo pipefail
root=$(git -C "$(dirname "$0")" rev-parse --show-toplevel)
scenario=$root/server/tools/diffharness/scenarios/d1b-billing.json
pg_root=postgres://orbit:orbit@127.0.0.1:15432
tpl=go_d1b_bill_tpl
p=01a23dc1-0000-7000-8000-000000d1b
webhook_secret=whsec_d1b_test

declare -A tokens=(
  [bown]=d1b-owner-session-token-000000000000000000000000000000000000000
  [bmem]=d1b-member-session-token-00000000000000000000000000000000000000
  [bgst]=d1b-guest-session-token-000000000000000000000000000000000000000
  [bout]=d1b-outsider-session-token-0000000000000000000000000000000000000
  [dev]=d1b-dev-session-token-00000000000000000000000000000000000000000
)
declare -A users=([bown]=${p}0a1 [bmem]=${p}0a2 [bgst]=${p}0a3 [bout]=${p}0a4)
declare -A workspaces=([wt]=${p}0f1 [wr]=${p}0f2 [wp]=${p}0f3)

hash_sql() { # hash_sql DIALECT TOKEN
  local hash
  hash=$(printf '%s' "$2" | sha256sum | cut -d' ' -f1)
  if [ "$1" = pg ]; then echo "decode('$hash', 'hex')"; else echo "X'$hash'"; fi
}

sql_rows() { # sql_rows DIALECT
  local dialect=$1 now day=86400000 far=4102444800000 n=0
  now=$(date +%s%3N)
  local mem_key
  mem_key=$(printf '%s' bmem1b@example.com | sha256sum | cut -d' ' -f1)
  for key in bown bmem bgst bout; do
    local trial=NULL
    [ "$key" = bown ] && trial=$((now - day))
    echo "INSERT INTO users (id, email, normalized_email, display_name, password_hash, trial_started_at, created_at, updated_at) VALUES ('${users[$key]}', '${key}1b@example.com', '${key}1b@example.com', '$key one b', '!', $trial, $now, $now);"
  done
  echo "INSERT INTO used_trials (email_key, trial_started_at) VALUES ('$mem_key', $((now - 2 * day)));"
  for ws in wt wr wp; do
    local started=$((now - day)) name
    [ "$ws" = wr ] && started=$((now - 30 * day))
    case $ws in wt) name="Trial one b" ;; wr) name="Read-only one b" ;; wp) name="Paid one b" ;; esac
    echo "BEGIN;"
    [ "$dialect" = pg ] && echo "SET CONSTRAINTS ALL DEFERRED;"
    echo "INSERT INTO workspaces (id, name, owner_membership_id, trial_started_at, created_at, updated_at) VALUES ('${workspaces[$ws]}', '$name', '${workspaces[$ws]}0', $started, $now, $now);"
    echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${workspaces[$ws]}0', '${workspaces[$ws]}', '${users[bown]}', 'owner', $now, $now);"
    echo "COMMIT;"
    echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${workspaces[$ws]}1', '${workspaces[$ws]}', '${users[bmem]}', 'member', $now, $now);"
    [ "$ws" = wp ] || echo "INSERT INTO memberships (id, workspace_id, user_id, role, created_at, updated_at) VALUES ('${workspaces[$ws]}2', '${workspaces[$ws]}', '${users[bgst]}', 'guest', $now, $now);"
  done
  echo "INSERT INTO workspace_subscriptions (workspace_id, stripe_customer_id, stripe_subscription_id, plan, status, cancel_at_period_end, current_period_end, updated_at) VALUES ('${workspaces[wr]}', 'cus_d1b_ro', 'sub_d1b_ro', 'team', 'canceled', 0, $((now - 2 * day)), $now);"
  echo "INSERT INTO workspace_subscriptions (workspace_id, stripe_customer_id, stripe_subscription_id, plan, status, cancel_at_period_end, current_period_end, updated_at) VALUES ('${workspaces[wp]}', 'cus_d1b_paid', 'sub_d1b_paid', 'team-yearly', 'active', 1, $far, $now);"
  for key in bown bmem bgst bout dev; do
    local who="id = '${users[$key]:-}'"
    [ "$key" = dev ] && who="email = 'test@example.com'"
    echo "INSERT INTO sessions (id, token_hash, user_id, created_at, last_activity_at, idle_expires_at, absolute_expires_at) SELECT '${p}0c$n', $(hash_sql "$dialect" "${tokens[$key]}"), id, $now, $now, $far, $far FROM users WHERE $who;"
    n=$((n + 1))
  done
}

print_vars() { # print_vars QUERY_CMD
  local q=$1
  printf -- '--var dev_ws=%s' "$($q "SELECT id FROM workspaces WHERE billing_exempt = 1 ORDER BY created_at LIMIT 1")"
  for ws in wt wr wp; do printf -- ' --var %s=%s' "$ws" "${workspaces[$ws]}"; done
  for key in bown bmem bgst bout dev; do printf -- ' --var tok_%s=%s' "$key" "${tokens[$key]}"; done
  echo
}

case "${1:-}" in
sqlite)
  mkdir -p /tmp/d1b
  base=/tmp/d1b/base.sqlite
  rm -f "$base"
  sqlite3 -readonly "$root/data/orbit.sqlite" ".backup $base"
  sql_rows sqlite | sqlite3 "$base"
  echo "snapshot: $base" >&2
  print_vars "sqlite3 $base"
  ;;
pg)
  psql "$pg_root/orbit" -q -c "DROP DATABASE IF EXISTS $tpl" \
    -c "CREATE DATABASE $tpl TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LOCALE 'C.UTF-8'" >&2
  pid=$(ss -ltnp | grep ':24011 ' | grep -oP 'pid=\K[0-9]+' | head -1)
  key=$(tr '\0' '\n' <"/proc/$pid/environ" | sed -n 's/^ORBIT_APP_KEY=//p')
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" migrate run >&2
  ORBIT_APP_KEY=$key ORBIT_ENV=development ORBIT_DATABASE_URL="$pg_root/$tpl" "$root/target/debug/orbit" seed >&2
  sql_rows pg | psql "$pg_root/$tpl" -q -v ON_ERROR_STOP=1 >&2
  echo "pg template: $tpl" >&2
  print_vars "psql $pg_root/$tpl -Atc"
  ;;
bins)
  mkdir -p /tmp/d1b
  (cd "$root" && nice go build -tags webdist -o /tmp/d1b/orbit-go ./server/cmd/orbit)
  for side in rust go; do
    bin=$root/target/debug/orbit
    [ "$side" = go ] && bin=/tmp/d1b/orbit-go
    printf '#!/bin/sh\nHTTPS_PROXY=http://127.0.0.1:24206 https_proxy=http://127.0.0.1:24206 exec %s "$@"\n' "$bin" \
      >"/tmp/d1b/$side-orbit"
    chmod +x "/tmp/d1b/$side-orbit"
  done
  echo "/tmp/d1b/rust-orbit /tmp/d1b/go-orbit" >&2
  ;;
env)
  echo "export ORBIT_CLOUD=true ORBIT_STRIPE_SECRET_KEY=sk_test_d1b ORBIT_STRIPE_WEBHOOK_SECRET=$webhook_secret"
  echo "export ORBIT_STRIPE_PRICES='team:price_d1b_month, team-yearly:price_d1b_year' ORBIT_TRIAL_MEMBERS=2 ORBIT_TRIAL_TASKS=0"
  ;;
sign)
  # Each step whose stripe-signature header is ${sig_NAME} (now) or ${stale_NAME} (400 s ago) gets its text body
  # signed with the webhook secret.
  python3 -I - "$scenario" "$webhook_secret" <<'EOF'
import hashlib, hmac, json, re, sys, time
scenario, secret = sys.argv[1], sys.argv[2].encode()
now = int(time.time())
out = []
for step in json.load(open(scenario))["steps"]:
    header = step.get("header", {}).get("stripe-signature", "")
    match = re.fullmatch(r"\$\{(sig|stale)_(\w+)\}", header)
    if not match:
        continue
    t = now if match.group(1) == "sig" else now - 400
    mac = hmac.new(secret, f"{t}.".encode() + step["text"].encode(), hashlib.sha256).hexdigest()
    out.append(f"--var {match.group(1)}_{match.group(2)}=t={t},v1={mac}")
print(" ".join(dict.fromkeys(out)))
EOF
  ;;
*)
  echo "usage: $0 sqlite|pg|bins|env|sign" >&2
  exit 2
  ;;
esac
