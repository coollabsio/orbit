# D5 delegate recipe (docs databases, Rust → Go)

Goal: the Orbit backend is being rewritten from Rust to Go as a drop-in replacement (same DB, config, HTTP
contract). D5 ports docs databases. You port one area of it into the Go package
`server/internal/databases` (one package for the whole of D5, files mirror the Rust modules).

Read first: `docs/specs/2026-12-03-go-backend.md` (Rules, Agent rules), `server/PORTING.md` (handler pattern,
decoding, JSON rules, errors, tests), `AGENTS.md` section Databases. Then the foundation files of the package:
`databases.go` (types, errors, Store, open, writableViews, record), `model.go` (PropertyKind), `values.go`
(CellValue, parseValue, Convert), `viewconfig_types.go` (ViewConfig and its serde decoding), `configs.go`,
`computed.go`, `files.go`, `routes.go` (Register, scope, problem mapping), `stubs_*.go`, `stubs_routes.go`.

## Fences

- Work dir `/root/jean/orbit/grand-locust`. Shared worktree with many agents: never `git checkout`, `restore`,
  `stash`, `commit`, `go mod tidy`, crate-wide `cargo fmt`, or `cargo build`. Do not edit Rust files.
- Write only your own files (your brief lists them) plus: delete your stubs from `stubs_<you>.go` /
  `stubs_routes.go` when you write the real function; add a stub to another delegate's `stubs_<them>.go` when
  you need a function they have not written yet (same Go name and signature as the Rust function would get:
  lowerCamelCase of the Rust name, `(ctx context.Context, tx *sql.Tx, …)` first). You may fix a call site in a
  foundation file if a signature must change; say so in your report. Outside the package: only
  `<pkg>/zz_d5.go` files (say so).
- Keep `go build ./server/internal/databases/` and `go vet` green after every step. If the build breaks in a file
  you do not own, wait a minute and retry; do not edit that file.
- Low CPU: `nice` for go test and harness runs. No full test suites.
- Ports 24150–24158 for your own servers (24159 is the prep script's). Postgres databases only `go_d5_*` on
  127.0.0.1:15432 (`postgres://orbit:orbit@127.0.0.1:15432/orbit`), dropped at the end.

## Port rules

- Read the Rust code of your scope fully. Keep the same SQL meaning (same SQL text where possible, `$n`
  placeholders), results, ordering, validation errors (field paths), status codes, problem codes and texts,
  and JSON bytes. Keep Rust's names (lowerCamelCase) so a reader can compare. When Rust has a bug, keep it and
  list it in your report.
- JSON: serde shapes exactly. f64 values encode with `jsonx.Float` (serde writes `3.0`, Go `3`). Raw JSON
  values (`serde_json::Value`) decode with `jsonx.Decode` (numbers stay `json.Number`). Maps encode with sorted
  keys (serde's BTreeMap and Value objects). Nested request structs with `deny_unknown_fields` and required
  fields decode with an UnmarshalJSON that calls `httpx.DecodeStrict` on a plain alias (see
  `viewconfig_types.go`).
- Transactions: the scope the Rust code uses (`ImmediateTransaction`, `WorkspaceTransaction(ws.String())`,
  `Transaction` for reads). No network calls inside. After a database error do not continue the transaction.
- Calls up into pages, collab, billing, live: through `internal/hooks` (add a hook in `hooks/zz_d5.go` with a
  do-nothing default; say so). Existing: `hooks.RevalidateDocs`, `hooks.EnsureTrialCapacity`.
- Time zones (jiff in Rust): Go `time.LoadLocation`; the binary must embed tzdata (`import _ "time/tzdata"` in
  one file of the package).

## Tests

- Port the behavior tests of your area from `apps/server/tests/<files in your brief>` as Go tests in
  `server/internal/databases/<area>_test.go`, on both backends (`testdb.EachBackend`, see
  `server/internal/teamspaces/teamspaces_test.go` and `server/internal/testdb`). Keep tests to behavior that can
  break silently; skip ones that only restate the code. Check that a test fails when you break the code.
- Run: `nice go test ./server/internal/databases/ -run <YourTests>` and the same with
  `ORBIT_TEST_POSTGRES_URL=postgres://orbit:orbit@127.0.0.1:15432/orbit`.
- Database pages: until D4 ports pages, tests create a database page with SQL (see the helper in
  `fixtures_test.go` once it exists, or write `insertDatabasePage` there if you are first: a `pages` row of kind
  `database` plus the schema rows Rust's `insert_schema` writes).

## Parity (differential harness)

- `server/tools/diffharness/README.md`. Base: `server/tools/diffharness/scenarios/d5-prep.sh sqlite` (and
  `pg`) prints `--var` flags (workspace, bearer tokens, db_a, db_b, db_private, host page). Send
  `Authorization: Bearer ${tok_owner}` on every step (no cookies, so no origin header needed).
- Write hand scenarios `server/tools/diffharness/scenarios/d5-<area>.json` for every route of your area: many
  property types, filters and sorts, error cases (no session, bad ids, bad bodies, 404s, 409s, 422 field paths,
  locked database). Replay Rust vs Rust first (`--b-bin target/debug/orbit`) to prove the scenario is stable,
  then Rust vs Go with `--prefix /api/v1/workspaces/{id}/databases` until clean, on SQLite
  (`--snapshot /tmp/d5/base.sqlite`) and Postgres (`--pg-template go_d5_template`). Build the harness once:
  `go build -o /tmp/diffh-d5 ./server/tools/diffharness`. Another delegate may run the prep script; if
  `/tmp/d5/base.sqlite` exists, reuse it (do not re-run prep while another replay runs).

## Report

Your final message: files written, routes ported, tests (names, both backends pass), parity result per
scenario (command and summary line), Rust bugs kept, open items, edits outside your files.

## State when you start (2026-12-04)

The package builds and vets green. Written by D5 (the parent, do not rewrite, only fix call sites if a signature
must change): databases.go, model.go, values.go, files.go, viewconfig*.go, viewkinds.go, configs.go, computed.go,
helpers.go, unique_id.go, search.go, properties.go, views.go, links.go, rows.go, routes.go. The parent also writes
query.go, moves.go, get.go and routes_schema.go / routes_rows.go now, in parallel with you. Stubs you replace live
in stubs_a3.go (formulas), stubs_a4.go (relations), stubs_b1.go (templates, buttons, forms) and stubs_routes.go.
Other delegates work in the same package at the same time: save a file only when it compiles (write it in full,
then build); never leave the package red for more than a minute.

Handlers: copy the shape of the Rust handler in apps/server/src/database_routes.rs (and database_routes/<area>.rs):
`ws, db, actor, err := h.scope(c)`, decode the body with `c.DecodeJSON(&body)`, call the Store method, map store
errors with `problem(err)`, write with the status Rust uses. Read `server/internal/teamspaces` for a finished
example of a handler file in this codebase.
