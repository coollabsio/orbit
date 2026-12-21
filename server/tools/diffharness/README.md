# diffharness

`diffharness` proves that the Go server behaves like the Rust server. It replays recorded traffic against
both servers, which start from copies of one database, and reports every difference in status, headers,
JSON, websocket frames and final database rows.

```bash
go build -o /tmp/diffh ./server/tools/diffharness
/tmp/diffh replay --snapshot data/orbit.sqlite server/tools/diffharness/scenarios/hand-task-crud.json
```

Put flags before the scenario files: Go's flag parser stops at the first file name.

Exit codes: `0` same, `1` differences, `2` harness error, `3` only routes that B does not serve yet.

## Replay

`replay` starts server A (default `target/debug/orbit`) and server B (default: builds `./server/cmd/orbit`).
The Rust code is no longer in the repository: build server A from tag `v0.5.1`.
Each server runs `serve` on a free loopback port, with its own copy of the base database and its own data
folder. Both get the same environment: the `ORBIT_*` variables of the dev server on `--env-port` (default
24011, values never printed), then the `ORBIT_*` variables of your shell.

The base database, in order of precedence:

- `--snapshot FILE`: a SQLite file, copied with `sqlite3 -readonly … .backup`.
- `SCENARIO.base.sqlite` next to the scenario (`record` writes it).
- A fresh database from `setup-token init`, for a scenario with `setup_token`. Replay swaps the recorded
  token for the new one.
- `--pg-template DB`: both sides run on Postgres copies of `DB` (`CREATE DATABASE diffh_… TEMPLATE DB` on
  `postgres://orbit:orbit@127.0.0.1:15432`). The copies are dropped at the end. The template must have no
  open connections, so do not use a database that a running server holds.

Useful flags:

- `--prefix /api/v1/workspaces/{id}/tasks` reports only steps whose route starts with the prefix (`{id}`
  stands for any UUID). All steps still run, because later steps need their state.
- `--attachments DIR` and `--backups DIR` copy a folder into each side's attachments or backups (a backup made
  before the run, for the admin backup routes).
- `--no-db` skips the database comparison.
- `-v` prints the status of every step on both sides. Use it for a hand-written scenario, where no recorded
  status shows that the steps work.
- `--keep` keeps the work folder with the databases and `server.log` of both sides.
- `--b-bin target/debug/orbit` runs Rust against Rust. A scenario must replay clean this way before it
  proves anything about Go.
- `--b-sql 'UPDATE …'` changes B's database before it starts, to plant a difference.

### Report

```
== step 34 GET /api/v1/auth/me
   body /display_name: A="Orbit Developer" B=null
   body /email: missing in B (A="test@example.com")
== db projects: 1 rows only in A, 1 only in B
   row id=01a2…: /task_counter: A=2 B=1
== not ported in B (route_not_found): 2
== blocked in B by an earlier failed step: 8
== drift: …
== summary: 11 steps compared, 1 differ, 2 not ported, 8 blocked, 6 tables differ
```

- **not ported**: B answered `404 route_not_found` and A did not. These are listed apart from real differences.
- **blocked**: B could not send a step, because a value from an earlier step that B failed is missing.
- **drift**: A's status differs from the recorded one. The base or the scenario no longer fits, and a clean
  result proves less.

## What the comparison normalizes

Both servers create ids, times and tokens at random. Before comparing, each side's output is rewritten:

| Value | Becomes |
|---|---|
| UUID v7 made after the run started | `<id:N>`, N = order of first appearance on that side; a new id seen only in the database is `<new-id>` |
| Time in ms or RFC 3339 between the run start and 400 days later | `<time>` |
| A 13-digit ms time in that range inside a text value (`icon_url` `?v=`) | `<time>` in the text |
| An RFC 3339 time in that range inside a text value (audit CSV export) | `<time>` in the text |
| Token that differs from the recording at the same JSON place (session, ticket, invitation) | `<val:N>` |
| `x-request-id` value, also inside bodies | `<request-id>` |
| Page cursor: lowercase hex of a JSON object with a `fingerprint` key (`next_cursor`) | `<cursor:JSON>`, the decoded JSON normalized |
| JSON of a WebRTC session description (`{"type": "offer"/"answer", "sdp": …}`, a call signal's `payload`) | `<sdp:TYPE mids=0,1>`: each SFU answers with its own ICE credentials, fingerprint and ports |
| `set-cookie` | name, `<set>`/`<empty>`, attributes; `Expires` dropped |
| argon2 PHC string | parameters kept, salt and hash hidden |
| Yjs client id of a server document (learned from sync frames) | `<client:N>` in frames and blobs |
| Keys in `awareness_volatile_keys` of a Yjs awareness state (user color) | `<random>` |

Ids and times from the base database are compared as they are: both sides start from the same base.

`config.json` sets the headers to compare by value (`headers`) or by presence (`presence_headers`), JSON
keys whose values are random (`volatile_keys`, numbers too), and the tables and columns the database comparison skips
(`ignore_tables`, `ignore_columns` as `table.column` or `*.column`). Add an entry only when a Rust vs Rust
replay shows that the value is random.

## Record

`record` is a reverse proxy that writes each exchange and each websocket frame to a scenario, in the order
they completed. It records `/api/`, `/oauth/`, `/mcp` and `/mail/f/` (change with `--record-prefix`).

Record a session in the web app on a copy of the dev database:

```bash
/tmp/diffh record --out my.json --snapshot data/orbit.sqlite \
  --origin http://127.0.0.1:25810 --listen 127.0.0.1:25811
# in another shell:
cd apps/web && VITE_API_PROXY=http://127.0.0.1:25811 bun run dev -- --host 127.0.0.1 --port 25810 --strictPort
```

Then open `http://127.0.0.1:25810`, use the app, and stop the recorder with Ctrl-C. `--snapshot` starts the
Rust server on a copy and keeps the copy as `my.base.sqlite`, so replay starts from the same state. Use
`--fresh` instead to start on a new database made by `setup-token init`. The recorder writes the setup URL
to `--setup-url-file`. `--target URL` records a server that is already running, but keeps no base.

`record-e2e.sh OUT.json [spec]` runs the web e2e tests (Playwright, `playwright.e2e.config.ts`) through
the recorder on a fresh database, on ports 25830/25831 instead of the fixed ports of `just e2e`.

The recorder replaces each password in a request body with `${password}`, `${password_2}`, … and keeps the
values in `vars`. It does not store cookies, `Authorization` or response `set-cookie`. Response bodies are
kept: record only dev seed or e2e data. Do not check in `*.base.sqlite`.

## Write a scenario by hand

```json
{
  "version": 1, "name": "…", "origin": "http://127.0.0.1:8888",
  "vars": {"email": "test@example.com", "password": "password"},
  "steps": [
    {"kind": "http", "method": "POST", "path": "/api/v1/auth/login",
     "header": {"origin": "${origin}"}, "json": {"email": "${email}", "password": "${password}"}},
    {"kind": "http", "method": "GET", "path": "/api/v1/workspaces", "capture": {"ws": "/0/id"}},
    {"kind": "ws_open", "conn": "events", "path": "/api/v1/workspaces/${ws}/events",
     "header": {"origin": "${origin}"}},
    {"kind": "ws_recv", "conn": "events"},
    {"kind": "ws_close", "conn": "events"}
  ]
}
```

- `kind`: `http`, `ws_open`, `ws_send` (client frame), `ws_recv` (wait up to `--frame-wait` for the next
  server frame), `ws_close` (reports frames that arrived but no `ws_recv` asked for).
- A body or frame is `json`, `text` or `binary` (base64).
- `multipart` sends a `multipart/form-data` body (boundary `diffh-boundary`; a `content-type` in `header`
  wins). Each part has a `name`, an optional `filename` and `content_type`, and `text` or `binary` (base64)
  content; `repeat` sends the content that many times (a large file in a short scenario).
- `capture` names values for later steps: a JSON pointer into the response body, or `header:<name>`.
  A pointer or header can end in `|after:<marker>` to keep the text after the marker (`/url|after:token=`),
  then `|before:<end>` to drop the text from `<end>` on (`header:content-security-policy|after:'nonce-|before:'`). A last `|base64` encodes the captured text (for a Basic
  `authorization` header).
  A captured token is replaced by a placeholder in every later output of its side, so a random nonce compares equal.
  `${name}` works in paths, header values and bodies. `${origin}` is the scenario origin. `--var k=v` sets or
  overrides a variable.
- Cookies are kept per side. A browser-style request needs an `origin` header. A sign-in without one gets
  its token in the body (the native client mode).

See `scenarios/hand-task-crud.json` for a full example.

## Route list

```bash
/tmp/diffh routes --snapshot data/orbit.sqlite [--prefix /api/v1/workspaces/{workspace_id}/tasks]
```

`routes` sends each method and path of `packages/api/src/generated/openapi.json` to both servers without a
session, with a dummy UUID for each path parameter. It compares the status and problem `code`. A route that
B answers with `route_not_found` and A does not is listed as `missing`. Use `--a-url/--b-url` to probe
running servers.

## Check the harness itself

`selftest/` is a stand-in for B: it runs the Rust binary behind a proxy that answers `route_not_found` for
paths that contain `/chat/` (`DIFFH_SELFTEST_UNPORT`), and that removes `email` and sets `display_name`
to null in `/api/v1/auth/me`. A replay against it must report those differences:

```bash
go build -o /tmp/diffh-selftest ./server/tools/diffharness/selftest
DIFFH_SELFTEST_RUST=$PWD/target/debug/orbit /tmp/diffh replay --b-bin /tmp/diffh-selftest \
  --snapshot data/orbit.sqlite server/tools/diffharness/scenarios/dev-seed-browse.json
```

## Scenarios

| File | Base | Content |
|---|---|---|
| `dev-seed-browse.json` | dev seed (`--snapshot data/orbit.sqlite` or `--pg-template`) | Sign in, home, tasks, a task with its collab editor, docs, chat: 105 requests, 11 websockets. Timing noise: `Max-Age` of the `set-cookie` of `GET /auth/me` (ceil of the seconds left of a 90-day session) differs by 1 when the two sides cross the 1-second mark since the sign-in at different steps; Go against Go shows it too |
| `setup-task-comment.json` | fresh (no flag) | Setup, onboarding, new task, comment, priority |
| `hand-task-crud.json` | dev seed | Hand-written: sign in, create, update, stale update (409), read, delete a task |
| `d2a-attachments.json` | `d2a-base.sh BASE` | Hand-written: task and comment attachments, with every error and role (79 steps) |
| `d2a-icons.json` | `d2a-base.sh BASE` | Hand-written: project icons (33 steps) |
| `d2a-storage.json` | `d2a-base.sh BASE` | Hand-written: workspace storage, largest files, file delete, bucket settings (58 steps) |
| `d2a-limits.json` | `d2a-base.sh BASE 2000`, `ORBIT_UPLOAD_MAX_FILE_BYTES=2048 ORBIT_UPLOAD_MAX_REQUEST_BYTES=4096` | Hand-written: upload size limits and the storage quota (9 steps) |
| `d7b-inbound.json` | `d7b-base.sh BASE` | Hand-written: mail from a Postmark webhook (auth, routing, delivery, rejections; 16 steps). Clean result: only `attachment_blobs` differs (sealed blobs have a random nonce) |
| `d2-workspaces.json` | `d2-prep.sh` | Hand-written: workspace list, create, get, rename, task properties, trash, restore, owned limit (101 steps) |
| `d2-members.json` | `d2-prep.sh` | Hand-written: members, profiles, notes, roles, custom roles, removal, ownership transfer (110 steps) |
| `d2-roles.json` | `d2-prep.sh` | Hand-written: custom roles and member project grants (88 steps) |
| `d2-invitations.json` | `d2-prep.sh`, `ORBIT_RATE_LIMIT_INVITATION_PER_MINUTE=1000` | Hand-written: invitations, preview, accept signed in and by registration (83 steps) |
| `d2-guest-join.json` | `d2-prep.sh` | Hand-written: a guest joins its private channel through registration (9 steps) |
| `d2-invite-mail.json` | `d2-prep.sh`, `ORBIT_RATE_LIMIT_INVITATION_EMAILS_PER_INVITER_PER_DAY=1` | Hand-written: invitation emails and their daily limit (6 steps) |
| `d2-audit.json` | `d2-prep.sh` | Hand-written: workspace audit, installation audit and its CSV export (38 steps) |
| `d4-pages.json` | `d4-prep.sh` | Hand-written: page CRUD, tree, moves, trash, search, purge, duplicate, favorites, recent, lock, versions, private pages, every role (132 steps) |
| `d4-comments.json` | `d4-prep.sh` | Hand-written: page comment threads, replies, mentions, resolve, moderation (37 steps) |
| `d4-files.json` | `d4-prep.sh` | Hand-written: page file upload and download, with every error (22 steps) |
| `d4-export-errors.json` | `d4-prep.sh` | Hand-written: page export errors; `d4-export-compare.py` compares the ZIPs (15 steps) |
| `d4-collab-socket.json` | `d4-prep.sh` | Hand-written: page collab socket handshake and its refusals (25 steps) |
| `d4-collab-recorded.json` | dev seed (`--snapshot data/orbit.sqlite`) | Recorded: two browsers co-edit a page: edits, cursors, reconnect, a comment, a file (449 steps) |
| `d6-chat-conversations.json` | `d6-prep.sh` | Hand-written: chat channels, DMs, members, categories, order, archive, with every error and role (303 steps) |
| `d6-chat-messages.json` | `d6-prep.sh` | Hand-written: chat messages, threads, quotes, reactions, pins, forwards, search, delete (319 steps) |
| `d6-chat-state.json` | `d6-prep.sh` | Hand-written: chat read state, notify levels, favorites, unread, follows, read-all and restore (175 steps) |
| `d6-chat-live.json` | `d6-prep.sh` | Hand-written: the live socket: handshake errors and refusals, hello, replay or resync, event recipients, typing, activity, bad frames (131 steps) |
| `d6-push.json` | `d6-push-prep.sh`, `$(d6-push-prep.sh env)` | Hand-written: push key, browser subscriptions, APNs and FCM phones, test push, notification preferences, with every error (179 steps) |
| `d6-push-off.json` | `d6-push-prep.sh`, no `ORBIT_APNS_*`/`ORBIT_FCM_*` | Hand-written: APNs and FCM registration on a server without their keys (17 steps) |
| `calls-admin.json`, `calls-p2p.json`, `calls-sfu.json`, `calls-voip.json` | `calls-prep.sh sqlite` or `pg`, `$(calls-prep.sh env)`, `$(calls-prep.sh bins RUST GO)`, `--config scenarios/calls-config.json --env-port 0 --frame-wait 5s`; voip also `$(d6-push-prep.sh env)` | Hand-written: Admin → Calls and the ICE test; peer-to-peer calls (join, rejoin, flags, heartbeat, signals, leave, decline, rings, the ring decline token); Relay calls and the SFU's answers on the live sockets; VoIP phones and the calls preference, with every error and role (82, 159, 76, 40 steps) |
| `d8b-webhooks.json` | `d8b-webhooks-prep.sh`, `--frame-wait 1.5s`, receiver on 24225 | Hand-written: outgoing webhook routes, every error and role, task events, deliveries, retry and cancel (137 steps) |
| `d8b-mcp-transport.json` | `d8b-mcp-prep.sh` (pass its `--var` flags) | Hand-written: /mcp transport: initialize, discover, tools/list, headers, sessions, origins, credentials (247 steps) |
| `d8b-mcp-tools.json` | `d8b-mcp-prep.sh` with its `--attachments` folder, `ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=100000` in the shell; filter the report with `scenarios/d8b-revision-filter.py` | Hand-written: tools/call of every ported tool (the 37 mail tools included) with valid and invalid input, scopes and grant, then each of the 175 listed tools with an unknown argument (1121 steps). Made by `scenarios/d8b-mcp-tools.py` |
| `d8b-api-tokens.json` | `d8b-mcp-prep.sh` | Hand-written: the /api-tokens routes, errors and roles, and the new, revoked and expired tokens on /mcp (54 steps). Made by `scenarios/d8b-api-tokens.py` |
| `d8a-import.json` | `d8a-import-prep.sh sqlite` or `pg` (template `go_w4a_s2_tpl`; pass its `--var` flags), `ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=100000` in the shell | Hand-written: imports through the public API: `tasks:import` token rules (needs `tasks:write`, a creator demoted from admin, a member's token), imported tasks (number, dates, creator, no notifications), `external_id` repeats, lengths and the trash, imported comments (author, dates, threads, mentions), setup writes, relations, updates without sub-issue automation (182 steps). Made by `scenarios/d8a-import.py` |
| `d8b-webhooks-delivery.json` | the same | Hand-written: task events delivered to a local receiver (2xx, 500, 410, 302, closed port); the receiver compares what both servers send (30 steps) |
| `d10-backup-items.json` | `d10-backup-items-prep.sh` | Hand-written: a backup's workspaces and items, and restores of pages, a database, a row and tasks from it, with every error (66 steps) |
| `d10-github-settings.json`, `d10-github-pulls.json`, `d10-github-webhooks.json`, `d10-github-discord.json` | `d10-github-prep.sh sqlite` or `pg`, `d10-github-prep.sh bins`, `--a-bin /tmp/d10g/rust-orbit --b-bin /tmp/d10g/go-orbit --config scenarios/d10-github-config.json` | Hand-written: GitHub settings, App manifest and client, member connect flow; pull request list, review and merge against the demo GitHub; signed webhook deliveries; Discord events (122, 125, 64 and 24 steps). Timing noise on Postgres: `notifications.pushed_at` of `d10-github-webhooks` is null on one side when its 2 s inbox push loop runs after the last step (Rust against Rust started 1.9 s apart shows it too) |
| `w5-w5a-pubhooks.json`, `w5-w5a-account.json`, `w5-w5a-teamspaces.json` | `w5-w5a-prep.sh sqlite` (`/tmp/w5a/base.sqlite`) or `pg` (template `go_w5a_tpl`); each prints the `--var` flags; made by `w5-w5a-scenarios.py`; pubhooks needs `--frame-wait 1.5s` and the d8b receiver on 127.0.0.1:25001 | Hand-written: public API webhooks (every role and error, deliveries, retry, rotate), avatar upload/read/remove and TOTP setup, teamspace create/update/move/delete with every role (105, 74, 90 steps) |
| `w5-w5c-mail.json`, `-docs.json`, `-export.json`, `-chat.json`, `-auth.json`, `-imports.json`, `-admin.json` | `w5-w5c-prep.sh sqlite` (`/tmp/w5c/base.sqlite`) or `pg` (template `go_w5c_tpl`); each prints the `--var` flags (`w5-w5c-prep.sh vars-sqlite` / `vars-pg` print them again, with a fresh `totp_code`); `--config w5-w5c-<name>-config.json` where the file exists; made by `w5-w5c-scenarios.py`. mail and docs: `--attachments data/attachments`; export, chat, imports: `--frame-wait 1.5s`; chat: `w5-w5c-click-receiver.py 25291` and `--var click_port=25291`; admin: `w5-w5c-s3-stub.py 25292` and `--var s3_port=25292`; imports and the image step of chat need the internet | Hand-written success cases (2xx) of routes no other scenario answers with 2xx: mail domains, providers, receipts, retries, file links, Postmark events, test address; public doc version restore; public exports; a button click with a stand-in integration; password, email, recovery, registration, two-factor and account deletion; scanned imports that start and fail on the source's 401; instance S3 settings (26, 5, 9, 12, 22, 18, 3 steps) |
| `d1b-billing.json` | `d1b-billing-prep.sh sqlite` or `pg`, `$(d1b-billing-prep.sh env)`, `--a-bin /tmp/d1b/rust-orbit --b-bin /tmp/d1b/go-orbit` | Hand-written: Orbit Cloud billing: trial, billing view, checkout and portal (Stripe unreachable), the read-only guard, trial limits, the signed Stripe webhook, the cancel job of a deleted workspace (76 steps) |
| `d1b-admin.json` | `d1b-admin-prep.sh sqlite` or `pg`, `ORBIT_UPDATE_CHECK=false` | Hand-written: instance admin settings (registration, OIDC provisioning, custom pages, mail server, S3, sign-in providers, storage, limits, job limits), users, accounts (suspension, admin, recovery link, two-factor reset, email), alerts, update, backups, image compression, with every error (226 steps). Clean result: the backup ZIP bytes (step 216, on both databases; Rust vs Rust differs too) and its `byte_size` on Postgres, and `image_compression.running` of the compress step, differ by timing |
| `d1b-oauth.json` | dev seed | Hand-written: the OAuth 2 server for MCP clients: discovery, client registration, authorization with PKCE, consent, approval and denial, the token exchange, refresh rotation and reuse, revocation, grants and disconnect, with every extractor rejection and OAuth error (146 steps) |
| `d1b-providers.json` | dev seed, `d1b-fake-oidc.py 24209` and `ORBIT_OIDC_*` (see below) | Hand-written: sign in with OpenID Connect: start, callback, exchange, password link, connect and confirm, native redirect, connected accounts, with every rejection (143 steps) |
| `d1b-passkeys.json` | dev seed | Hand-written: the passkey routes up to the authenticator (options, every rejection; localhost origin). The ceremonies themselves need a browser: see below (53 steps) |
| `d9b-linear.json`, `d9b-asana.json`, `d9b-trello.json` | `d9b-prep.sh sqlite` (pass its `--var` flags); made by `d9b-scenarios.py` | Hand-written: the import routes of each source on imports in every state: list, view, tree, start validation, cancel, privacy, roles, auth, bad ids and bodies (47 to 49 steps). No step sends a well-formed key, because the Rust binary only talks to the real Linear, Asana and Trello hosts; the import runs are covered by the Go tests against `linearfake`, `asanafake` and `trellofake` |
| `d9a-notion.json` | `d9a-prep.sh` (pass its `--var` flags); made by `d9a-scenarios.py` | Hand-written: the Notion import routes on imports in every state (ready, importing with progress, completed with a report and a failed item, failed, another member's): list, view, tree, start validation, cancel, privacy, roles, auth, bad ids and bodies (59 steps). No step sends a token Notion could accept: the Rust binary only talks to api.notion.com; the import runs are covered by the Go tests against a fake Notion server |
| `d9a-e2e.py` (a script, not a scenario) | `d2b-prep.sh sqlite any` (`--base`) or a Postgres template (`--pg-template`) | Runs the Obsidian and Orbit imports end to end on both servers: vault upload, scan, start, wait for the jobs, error paths, and the full and personal Orbit exports in `orbitimport/testdata` (made by the Rust server). Compares the 28 responses, then the databases with `dbdiff`. Sets `RUST_MIN_STACK`, because the Rust debug build overflows the stack in `orbit.import` |

Ids of another dev seed are learned from the responses, so the dev seed scenarios also replay on a seed
that is not the recorded one.

The `d2a-*` scenarios need their own base: `scenarios/d2a-base.sh BASE [headroom_bytes]` copies the dev seed,
adds an admin, a guest, an outsider, a private project and the outsider's workspace, and writes `BASE.vars`.
Replay with `--snapshot BASE $(cat BASE.vars)`. `scenarios/d2a-scenarios.py DIR` writes the four files again.

The `d6-chat-*` scenarios need `scenarios/d6-prep.sh sqlite` (writes `/tmp/d6/base.sqlite`) or `d6-prep.sh pg` (template
`go_d6_chat_template`); each prints the `--var` flags. Replay with `--snapshot /tmp/d6/base.sqlite` or
`--pg-template go_d6_chat_template` and those flags. `scenarios/d6-scenarios.py DIR` writes the files again.

The `d2-*` scenarios need `scenarios/d2-prep.sh sqlite` (writes `/tmp/d2/base.sqlite`) or `d2-prep.sh pg` (template
`go_d2_tpl`); each prints the `--var` flags. Replay with `--snapshot /tmp/d2/base.sqlite` or `--pg-template go_d2_tpl`
and those flags. `scenarios/d2-scenarios.py DIR` writes the files again.

The `d4-*` scenarios need `scenarios/d4-prep.sh sqlite` (writes `/tmp/d4/base.sqlite`) or `d4-prep.sh pg` (template `go_d4_template`); each prints the `--var` flags (save them as `/tmp/d4/vars`, which `d4-export-compare.py` reads). Replay with `--snapshot /tmp/d4/base.sqlite` or `--pg-template go_d4_template` and those flags. `scenarios/d4-scenarios.py DIR` writes the hand-written files again. `scenarios/d4-export-compare.py --b-bin BIN` compares the export ZIPs of the two servers entry by entry.

The `calls-*` scenarios run a Rust and a Go server with an SFU and a TURN server each, on one host: `calls-prep.sh bins
RUST GO` writes wrappers that give each side its own UDP ports. `eval "$(calls-prep.sh env)"` exports a throwaway
`ORBIT_APP_KEY` (kept in `~/.cache/orbit-diffh-calls/app.key`; the seed runs with it, so replay with `--env-port 0`)
and the call variables. `calls-prep.sh sqlite` (writes `~/.cache/orbit-diffh-calls/base.sqlite`) or `calls-prep.sh pg`
(template `go_calls_tpl`) migrate and seed a base with the Rust binary (`CALLS_DIFFH_RUST`, default
`target/debug/orbit`) and print the `--var` flags. `calls-config.json` hides the per-side ports, the TURN credentials
and the ICE URLs (the built-in TURN server of each side has its own port), the sealed TURN secret column, the two
tables of migrations newer than the Rust build, and `message_count` / `read_count`: Go counts the call row as unread for
the others (a missed call shows), which the Rust build forgot. A valid
ring decline token is made under each side's own call id, so the scenario sends only refused tokens; the Go tests
cover a valid one. `scenarios/calls-scenarios.py DIR` writes the files again (`calls-offer.json` is the WebRTC offer
the scenarios send to the SFU).

The `d6-push*` scenarios need `scenarios/d6-push-prep.sh sqlite` (writes `/tmp/d6push/base.sqlite`) or `d6-push-prep.sh pg`
(template `go_d6_push_template`); each prints the `--var` flags. The base has a fixed VAPID key and no unpushed
notifications, so no step reaches a real push service. For `d6-push.json`, first run `eval "$(scenarios/d6-push-prep.sh env)"`:
it exports throwaway APNs and FCM keys. `scenarios/d6-push-scenarios.py DIR` writes the files again.

The `d1b-billing.json` scenario needs Orbit Cloud on both sides and signatures made at replay time:

```bash
S=server/tools/diffharness/scenarios
$S/d1b-billing-prep.sh bins                   # wrappers that send Stripe calls to a closed proxy port (24206)
eval "$($S/d1b-billing-prep.sh env)"          # ORBIT_CLOUD, Stripe keys and prices, trial limits
/tmp/diffh replay --a-bin /tmp/d1b/rust-orbit --b-bin /tmp/d1b/go-orbit --snapshot /tmp/d1b/base.sqlite \
  $($S/d1b-billing-prep.sh sqlite) $($S/d1b-billing-prep.sh sign) $S/d1b-billing.json
```

Use `$($S/d1b-billing-prep.sh pg)` and `--pg-template go_d1b_bill_tpl` for Postgres. The signatures expire after 5
minutes, so run `sign` in the replay command. The Rust server cannot be pointed at a fake Stripe (fixed API base,
built-in TLS roots), so the Stripe calls of both sides fail the same way: checkout and portal replay their 502 paths
and the sync and cancel jobs fail and wait. `d1b-billing-scenario.py` writes the scenario again.

The `d1b-admin.json` scenario needs `scenarios/d1b-admin-prep.sh sqlite` (writes `/tmp/d1b-admin/base.sqlite`) or
`d1b-admin-prep.sh pg` (template `go_d1b_admin_tpl`); each prints the `--var` flags. Replay with
`ORBIT_UPDATE_CHECK=false` (the Rust update check asks a fixed URL) and Mailpit running (the test email and the account
notices go there). `scenarios/d1b-admin-scenario.py DIR` writes the file again. The S3 save reaches only a closed port
(502); no step saves a working bucket.

The `d10-backup-items.json` scenario needs `scenarios/d10-backup-items-prep.sh sqlite` (writes `/tmp/d10bi/`) or
`d10-backup-items-prep.sh pg` (template `go_d10_w_bi_tpl`, files in `/tmp/d10bi-pg/`). The script writes the items
through the Rust server on port 24256 (`d10-backup-items-seed.py`), makes an encrypted backup with `orbit backup
create`, then changes the items. It prints all replay flags, `--attachments` and `--backups` included.
`scenarios/d10-backup-items-scenarios.py DIR` writes the scenario again.

The `d10-github-*.json` scenarios run against the development demo GitHub (`ORBIT_DEV_DEMO_GITHUB=1`): each server
starts its own in-process stand-in with the same sample data, because the Rust server cannot call any other local GitHub.
The harness drops `ORBIT_DEV_*`, so `d10-github-prep.sh bins` writes wrappers that set the flag and start both servers
on the same whole second (the demo dates its sample data from that second). `d10-github-config.json` adds the
encrypted GitHub columns and `authorize_url` (random state, PKCE challenge and demo port). `scenarios/d10-github-scenarios.py
DIR` writes the files again.

The workspace export has no replay file: `scenarios/d10-export-compare.py sqlite|pg --b-bin /tmp/d10w-orbit` drives
both servers itself. Run `scenarios/d10-export-prep.sh sqlite` (writes `/tmp/d10w/base.sqlite`) or `d10-export-prep.sh
pg` (template `go_d10_w_exp_tpl`) first; both write `/tmp/d10w/vars`. The script builds rich content through the Rust
server (tasks with every field kind, pages, a database, comments, chat, files), copies it to both sides, then runs the
export routes with every error, the job and the personal export. It compares statuses, JSON, download headers, the
`workspace_exports` and audit rows, and the ZIPs entry by entry (name, order, method, mode, content). It uses ports
24254 and 24255 and drops its Postgres databases at the end.

The `d8b-mcp*` and `d8b-api-tokens` scenarios need `scenarios/d8b-mcp-prep.sh sqlite` (writes
`/tmp/d8b-mcp/base.sqlite`) or `d8b-mcp-prep.sh pg` (template `go_d8b_mcp_tpl`); each prints the `--var` flags,
and the folder with the dev seed's raw mail to pass as `--attachments` (the mail tools read it). `D8B_MCP_DIR` and
`D8B_MCP_TPL` change the output folder and the template name.
`d8b-mcp-tools.json` sends more calls per token than the default rate limit allows, so set
`ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=100000` in the shell (the harness passes the shell's `ORBIT_*` to both
servers); else both sides answer 429 from the middle on, and the steps compare equal without testing anything.
The token API shows a task's or doc's version as a revision, a hash of the version and `updated_at`, so every
revision differs between the servers: run `scenarios/d8b-revision-filter.py REPORT`, which drops those lines (the
steps that send a revision back still prove that each side accepts its own).

The `d8b-webhooks*` scenarios need `scenarios/d8b-webhooks-prep.sh sqlite` (writes `/tmp/d8b-wh/base.sqlite`) or
`d8b-webhooks-prep.sh pg` (template `go_d8b_wh_tpl`); each prints the `--var` flags. Their webhooks post to
`scenarios/d8b-webhooks-receiver`, which must listen on `127.0.0.1:24225` with the dev server's `ORBIT_APP_KEY` in
its environment (it finds each delivery in the replay's databases to check its signature):

```bash
go build -o /tmp/d8b-wh-recv ./server/tools/diffharness/scenarios/d8b-webhooks-receiver
ORBIT_APP_KEY=… /tmp/d8b-wh-recv serve --log /tmp/d8b-wh/received.jsonl &
/tmp/diffh replay --frame-wait 1.5s --snapshot /tmp/d8b-wh/base.sqlite $(d8b-webhooks-prep.sh sqlite) scenarios/d8b-webhooks-delivery.json
/tmp/d8b-wh-recv check --log /tmp/d8b-wh/received.jsonl   # empty the log before each replay
```

`check` pairs the deliveries of the two sides and compares their bodies byte for byte (ids, times and the task
revision masked) and their headers, and reports a signature that does not verify. `scenarios/d8b-webhooks-scenarios.py
DIR` writes the scenario files again.

The `d1b-*` scenarios sign in more often than the default rate limits allow. Replay them with
`ORBIT_RATE_LIMIT_AUTHENTICATION_PER_MINUTE=100000 ORBIT_RATE_LIMIT_GENERAL_PER_MINUTE=100000` in the shell.
`d1b-providers.json` needs a fake identity provider that both servers reach, and the OpenID Connect client in the
shell:

```bash
python3 $S/d1b-fake-oidc.py 24209 &
export ORBIT_OIDC_ISSUER=http://127.0.0.1:24209 ORBIT_OIDC_CLIENT_ID=orbit-test ORBIT_OIDC_CLIENT_SECRET=fake+secret \
  ORBIT_OIDC_DISPLAY_NAME=Fake
```

Google and GitHub talk only to the real providers, so the scenario covers them up to the start step; the Go tests in
`server/internal/identity/providers_test.go` cover them against a fake. The passkey ceremonies sign a random
challenge, so no recording can replay them: `server/internal/identity/passkeys_test.go` runs them with a software
authenticator, and a passkey made on either server was checked to sign in on the other with a Chromium virtual
authenticator. `d1b-*-scenario.py DIR` writes each file again.
