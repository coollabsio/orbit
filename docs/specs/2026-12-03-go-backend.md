# Rewrite the Orbit backend in Go (big bang)

Status: code complete on branch `orbit-backend-go-rewrite` (Rust deleted in `db447a96`), waiting for the staging run (P5) and the cutover release. Started 2026-12-03 at `221e650c`.

## Why

Rust build times: about 16 s for an edit of one file and 16.5 min for a release build in Docker (measured in
[`2026-11-24-server-crate-split.md`](2026-11-24-server-crate-split.md)). Before the cutover, measure the same
three numbers for Go and record them here.

## Rules

- The Go server is a drop-in replacement. An existing SQLite file or Postgres database, data volume, backup and
  configuration works with the new image and no manual step.
- The Rust server ships from `main` until the cutover. This branch holds both servers until the cutover release.
- Go code lives in `server/` (`server/cmd/orbit`, `server/internal/...`). The module is the repo root
  (`go.mod`, `github.com/coollabsio/orbit`), because `go:embed` cannot read outside its package folder:
  `apps/server/migrations/embed.go` embeds the migration files where they are.
- `scripts/go-port-ledger` lists the backend commits on `main` that are not ported yet. The cutover is blocked
  while it lists one. Migrations need no port.
- Verify on a running dev env, not only with tests. Keep tests to behavior that can break silently.
- Keep code simple: the same names as the Rust code where it helps a reader compare, no extra layers.

## Compatibility contract

| # | Contract | Go rule |
|---|---|---|
| C1 | Migrations | Same files, same `schema_migrations` table (version, checksum, applied_at, app_version), checksum = lowercase SHA-256 hex of the file text, the same validation (duplicate, unknown, checksum mismatch, schema newer), the same advisory migration lock, a backup before a `.destructive` migration. Postgres catalog starts at the baseline 46. |
| C2 | Row formats | UUID v7 text IDs, `TimestampMillis` i64, 0/1 BIGINT flags, JSON columns with the serde field names and enum tags of the Rust types. |
| C3 | Secrets | `secret_box`: ChaCha20-Poly1305, stored as `nonce(12) ‖ ciphertext`, optional AAD. |
| C4 | Passwords | argon2 PHC strings, same parameters for new hashes. |
| C5 | Passkeys | Read the stored webauthn-rs JSON and map it to go-webauthn. |
| C6 | Yjs | yrs v1 update binaries in the page update log. See the spike result. |
| C7 | Backups | zstd + ChaCha STREAM format of `crates/platform/src/backup`. Old backups restore. |
| C8 | Postgres locks and cluster | Same advisory keys (`GLOBAL_KEY` 8030594652542121842, workspace `0x4F524257` + `hashtext(id)`, jobs `0x4F52424A`), same `LISTEN/NOTIFY` JSON. |
| C9 | Jobs | Same job kind names and payload JSON. |
| C10 | HTTP | Same routes, JSON, status codes, problem+json, cookies, websocket protocols, MCP tools, webhook signatures, OAuth tokens. |
| C11 | OpenAPI | `orbit openapi` output is identical to `packages/api/src/generated/openapi.json`. |
| C12 | Operations | Same `ORBIT_*` env vars, CLI subcommands, ports 8080 and 2525, UID 65532, volumes and paths. |

## Phases

| Phase | Work | Gate | State |
|---|---|---|---|
| P0 | Yjs spike: Go Yjs ports against yrs on real update logs | One port gives the same state and BlockNote JSON, or a fallback is chosen | done: `Deln0r/ygo` v1.61.0 plus a typed-attribute patch ([spike](2026-12-03-go-yjs-spike.md)) |
| P1 | Platform: config, DB, SqlBuilder, write locks, migration runner, jobs, errors, logging, files/S3, backups, secret box, argon2, CLI frame, embedded web build | 0 pending migrations on a copy of a real DB; equal fresh schema dumps (SQLite, Postgres); old backup restores | done: platform, backups byte-compatible both ways, pre-migration backup, pool wait limit |
| P2 | Differential harness and porting guide | Finds a planted difference | done: `server/tools/diffharness` (record, replay, routes, dbdiff) |
| P3 | Domains, in parallel | Harness has no diff, Go tests pass on both databases, OpenAPI part identical | done: every OpenAPI route and all 175 MCP tools in Go; `openapi_pending.txt` empty; `TestEverythingIsWired` passes |
| P4 | Full parity | Ledger empty, `api-check` clean, web and mobile work on Go, e2e passes | mostly done 2026-12-04: harness sweep clean on SQLite and Postgres (noise listed in the harness README), browser test of every area, mobile app check, Jean dev env runs Go. W5 (2026-12-04): every OpenAPI operation has a scenario, 727 of 747 with a 2xx (the rest need an external service or WebAuthn), all 175 MCP tools, OAuth, the token scope matrix, CLI, config errors, jobs, SMTP and websocket handshakes compared; `w5-*` scenarios. 2026-12-05: web e2e gives the same result on Go and Rust (`foundation-tasks.spec.ts` fixed; 17 specs out of date on both). |
| P5 | Staging on a copy of production data, at least 1 week | No errors, no data diff | open: the merge to `main` deploys Go to Coolify Cloud staging. The internal instance runs `go-preview` since 2026-12-04 |
| P6 | Cutover release: delete Rust, new Dockerfile, docs | Upgrade from the last Rust image works on SQLite and Postgres | Rust deleted 2026-12-05 (`db447a96`): `Dockerfile` is the Go image, the version comes from `apps/web/package.json` (`scripts/version.sh`, `-ldflags -X main.version` as the `ORBIT_VERSION` build arg in `image.yml`), one amd64 runner builds both images (QEMU for arm64), `scripts/go-upgrade-test.sh` (upgrade and rollback pass on SQLite and Postgres). 2026-12-04: KVM VM deploy as in `docs/self-hosting*.md`: 0.4.1 → Go (24 migrations), v0.1.0 → Go (destructive migrations, pre-migration backup), Postgres, rollback to 0.5.1: all pass; Rust HEAD dev data → Go → Rust on SQLite and Postgres: 543 GETs and all collab docs equal. Open: the release |

The cutover release adds no migrations, so a rollback to the last Rust image is an image-tag change.

## Build times (Go, measured 2026-12-03, 12 cores, under load)

| Build | Rust | Go (P1 code only, 239 packages) |
|---|---|---|
| Edit of one file | ~16 s | 0.4–0.5 s |
| Cold build | 113 s (debug lib) | 9.4–10.4 s |

Measure again at P4, when the Go code has its full size.

## Decisions

- The version comes from `"version"` in `apps/web/package.json`. `scripts/version.sh` reads it, and the image build
  sets it with `-ldflags "-X main.version=…"`, so `schema_migrations.app_version` stays correct.

## Work packages (parallel)

Wave 1 runs first. Wave 2 starts when W1a is done (it fixes the package layout and `server/PORTING.md`). Wave 3
starts when the domain packages it calls exist. Wave 4 tests everything.

| Id | Wave | Scope (Rust source) | Go target |
|---|---|---|---|
| W1a | 1 | HTTP core: `app.rs`, `router.rs`, `static_assets.rs`, `frame_origins.rs`, `metrics.rs`, problem errors, extractors, middleware, sessions and the auth extractor, workspace/project access checks, `serve`, OpenAPI file, dev env switch, package layout, `PORTING.md`, one small example domain | `server/internal/app`, `server/internal/httpx`, … |
| W1b | 1 | Platform rest: jobs, logging, IDs and time types, `secret_box`, argon2, files and blob store, `object_storage.rs`, `image_compression.rs`, integrity, backups (C7), pool wait limit, backup before destructive migrations, backup CLI | `server/internal/platform/...` |
| W1c | 1 | `crates/mail` | `server/internal/mail` |
| W1d | 1 | Collab core (pure): `collab/blocknote.rs`, `markdown_import.rs`, `markdown_merge.rs`, `sanitize.rs`, `update_too_deep`, the ygo fork with typed attributes | `server/internal/collab/doc` |
| W1e | 1 | Differential harness and traffic recorder (P2) | `server/tools/diffharness` |
| D1 | 2 | Identity and instance: `auth_routes*`, identity, two-factor, passkeys (C5), sign-in providers, account, `oauth.rs`, socket tickets, instance and environment settings, admin alerts, update check, billing | |
| D2 | 2 | Workspaces: `workspace_routes.rs`, workspaces, teamspaces, roles, members, project icons, audit, people import, custom pages, storage, attachments | |
| D3 | 2 | Tasks: `task_routes.rs`, tasks, task filter, fields, sub-issues, relations, recurrences, time entries, views | |
| D4 | 2 | Pages and collab hub: `page_*` routes, pages, comments, files, versions, mentions, page export, `collab/hub.rs`, socket, link preview | |
| D5 | 2 | Databases: `repositories/databases*`, `database_routes*` | |
| D6 | 2 | Chat and live: `chat_routes`, chat repositories, `live`, `realtime.rs`, `cluster.rs` (C8), `push` | |
| D7a | 2 | Mail data: `repositories/mail`, `mail_routes`, `email_quota.rs` | |
| D7b | 2 | Mail transport: `mail_send`, `mail_listener.rs`, `mail_intake.rs`, `mail_delivery.rs`, `mail_dns.rs`, `mail_hostname.rs`, `mail_certificate*` (ACME), `mail_image_proxy.rs`, `dev_mail_seed.rs` | |
| D8 | 3 | API surfaces: `public_api*`, `token_api*`, `mcp*`, `webhooks`, API tokens, idempotency | |
| D9a | 3 | Imports: `notion`, `obsidian`, `orbit_import` and their routes | |
| D9b | 3 | Imports: `linear`, `asana`, `trello`, `task_import.rs`, `import_routes.rs`, import notices | |
| D10 | 3 | Export and integrations: `export*`, `workspace_export*`, `backup_item*`, `github*`, `integration_routes.rs`, rest of `cli.rs`, dev seed | |
| W4 | 4 | Full test: harness replay of recorded traffic, web e2e on the Go server, live browser check of every area, mobile app check, upgrade test from the Rust image | |

## Agent rules

- Shared worktree: never `git checkout`, `restore`, `stash`, `commit` or crate-wide `cargo fmt`. Do not edit Rust
  files. Write only in the packages of your work package; for a missing function in another package, add it in
  a file named `<package>/zz_<your id>.go` and say so in your report.
- Keep `go build ./server/...` green after each step: other agents build the same module.
- Add dependencies with `go get <module>@<version>`; do not run `go mod tidy` while other agents work.
- Low CPU: no `cargo build` of the server (use the existing `target/debug/orbit`), `nice` for heavy runs, no
  full test suites.
- Read the Rust code of your scope and keep its behavior: the same SQL meaning, JSON, status codes, error
  codes and texts. When Rust has a bug, keep the behavior and list it in your report.
- Tests only for behavior that can break silently. Prove parity with the differential harness when it exists,
  and on the running dev env.
- Wave 2 rules: read `server/PORTING.md` and follow its layout. Register your routes only in your own
  `server/internal/app/mount_<domain>.go`; W1f owns `app.go` and `serve.go`. Update
  `server/internal/app/openapi_pending.txt` only with its `-update-pending` command, never by hand.
- Ports and databases: each agent uses only its own port block (in its brief) and Postgres databases named
  `go_<id>_*` on 127.0.0.1:15432, and drops them at the end. The Rust dev env (24010/24011) stays running.
- Parity: `server/tools/diffharness` (see its README). Until D1 ports sign-in, sign in on Rust, copy the
  database after that, and reuse the session cookie on Go (as W1a did).
