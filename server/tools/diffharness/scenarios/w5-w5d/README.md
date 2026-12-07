# w5-w5d: non-HTTP parity scripts (Rust vs Go)

Scripts that compare `target/debug/orbit` with a Go build outside HTTP. They keep their work files in `/tmp/w5/d` and
read the Go binary from `/root/tmp-w5d/orbit-go-w5d` (change the paths at the top of a script to reuse it).

| Script | What it compares |
|---|---|
| `args.txt` | help text and clap errors of every subcommand and flag (run with `d10-cli-compare.sh RUST GO args.txt`) |
| `seq.sh`, `seq2.sh`, `cmp.sh`, `cmp2.sh`, `norm.sh` | a sequence of CLI commands on a fresh SQLite or Postgres database (`cmp.sh sqlite|pg`): stdout, stderr, exit code, then `dbdiff`; `orbit openapi` against `packages/api/src/generated/openapi.json` |
| `cfgmatrix.sh` | `config show` with every `ORBIT_*` name Rust reads set to 20 bad values, in development and production |
| `startup.sh` | `serve` on bad setups (bad port, bad URL, no app key on Postgres, non-C.UTF-8 database, newer schema, checksum mismatch, unreachable Postgres, taken port, bad TLS files) |
| `sched.sh`, `maint.sh`, `plant.py`, `shiftsql.py` | schedules created at startup; every periodic job on a database with planted old data (`plant.py` makes the data through the API, `shiftsql.py` moves every `*_at` column back) |
| `smtp_probe.py`, `smtpup.sh`, `smtp-all.sh` | 40 SMTP sessions against the inbound listener in direct, relay and not-a-relay mode, then `dbdiff` |
| `wsprobe.py`, `wsdyn.py`, `wsup.sh` | raw websocket handshakes and frames, and closes while connected (logout, trash, lock) |

The harness scenario `../w5-w5d-ws.json` (made by `../w5-w5d-ws.py`) replays the websocket cases with `ws_open` steps.
Base: the dev seed (`migrate run --seed`) or a Postgres template made the same way.
