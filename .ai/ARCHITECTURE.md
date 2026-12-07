# Architecture

## Backend composition

The server is one Go module. Packages sit in layers, and a package imports only packages of its own layer or a lower one (`server/internal/app/layers_test.go` checks it; the layers are in [`server/PORTING.md`](../server/PORTING.md)):

- `server/internal/platform/*` owns reusable infrastructure such as configuration, SQLite and Postgres setup, migrations, jobs, backup, files, identifiers, and timestamps.
- `server/internal/policy` owns the rules of roles and permissions. `httpx` owns the HTTP core (handlers, Problem Details, decoding, router, platform middleware, health).
- One package per domain (`tasks`, `pages`, `chat`, `mail*`, …) owns its store (plain SQL through `database/sql`) and its routes.
- `server/internal/app` owns the application wiring, and `server/cmd/orbit` owns the CLI and the production binary.

`app.Build(ctx, Config, Options)` in `server/internal/app/app.go` is the startup boundary. It validates configuration, opens and locks the database (SQLite file lock or Postgres advisory lock), creates any required pre-migration backup, runs migrations, performs a quick integrity check (`quick_check` on SQLite, a connection check on Postgres), checks storage, initializes auth and the one-time setup URL, verifies the embedded frontend contract, then builds the router. `orbit serve` binds only after this returns.

`httpx.Router` collects the routes that each domain registers in its mount file (`app/mount_<domain>.go`). `app` also adds liveness, readiness, embedded assets, SPA fallback, and the common platform middleware. Unknown `/api/*` paths return RFC 9457 Problem Details. Only non-API browser routes receive `index.html`.

Chat (`server/internal/chat`) keeps each member's unread count as counters that change in the transaction of the message, and makes no audit rows, so a message does not trigger a workspace refetch. `server/internal/live` is the live socket of a workspace (`GET /api/v1/workspaces/{id}/live`): an in-memory hub numbers events, keeps the newest 1,000 for a client that reconnects, and knows who is online. A chat write holds the hub's write lock from before its transaction until its events are published, so events go out in commit order.

The public router records bounded request counters. When `ORBIT_METRICS_LISTEN` is configured, a separate private listener exposes those identifier-free Prometheus metrics; it is disabled by default and never mounts `/metrics` on the public listener.

On shutdown, the HTTP server stops accepting new connections and drains active requests. Orbit then cancels retention and attachment reconciliation services. Durable job handlers get up to 30 seconds to finish. After that the server stops with an error, and leases recover naturally.

## Persistence and security

- SQLite uses WAL, foreign keys, a busy timeout, and one process ownership lock.
- Postgres (`ORBIT_DATABASE_URL`) uses an advisory ownership lock: shared by servers and online CLI commands (access mode `db.Shared`), exclusive for restore and reset. A server checks its lock connection every 5 s (`Database.VerifyOwnership`) and stops when it is lost. Write transactions take advisory locks by scope (`ImmediateTransaction`, `WorkspaceTransaction`, `JobsTransaction`; see [`AGENTS.md`](../AGENTS.md)). Several servers can share one Postgres database: `server/internal/live/cluster` carries live-socket and co-editing messages between them over `LISTEN`/`NOTIFY`, live events are numbered in `live_events`, and process-local state that must hold for all servers lives in the database (see `docs/operations.md`, Orbit Cloud). Rules for portable SQL are in [`AGENTS.md`](../AGENTS.md).
- Stores own explicit SQL and workspace scoping. HTTP handlers do not issue feature SQL.
- Major mutations use record versions and return conflict metadata.
- Session cookies are host-only, HTTP-only, SameSite Lax, and Secure in production.
- Insecure cookies are accepted only for an explicit loopback development listener.
- Forwarded transport, client address, and request IDs are trusted only from configured proxy networks.
- All API failures use Problem Details with stable codes and correlated request IDs.
- Attachments stream through bounded request handling and a local blob-store abstraction.
- Backups include the database (the SQLite file, or one `COPY` file per Postgres table), attachment files, checksums, and schema metadata.

## Frontend data boundaries

React Query and the generated OpenAPI client own persistent server state. Query keys begin with `['workspace', workspaceId]` for workspace-scoped data. Optimistic task writes snapshot relevant caches, roll back rejected requests, and refresh conflict state.

Identity, workspaces, tasks, comments, attachments, trash, sessions, docs, the inbox and chat use the API. Only the unrouted Mail UI (`features/mail`) still reads the in-memory mock store (`src/mock`); nothing routed imports it, so its seed data stays out of the production bundle.

Chat is the exception to the query-key rule: its keys begin with `['chat', workspaceId]`, outside the workspace prefix, because chat is not in the workspace change feed. `features/chat/api/httpClient.ts` implements the `ChatClient` contract; every write returns the chat events it caused, and the same events arrive for other members over the live socket (`liveSocket.ts`). `applyChatEvent` writes both into the cache.

## Frontend stack

- React 19, TypeScript 6, React Router 8
- TanStack Query and a generated `@hey-api` client
- Vite 8 and React Compiler
- Bun for installs, tests, generation, and builds
- Oxlint and plain CSS with semantic design tokens

`apps/web/index.html` applies the saved theme before paint. `App.tsx` owns routing and providers. `AppShell.tsx` owns global navigation, mobile chrome, and the command palette.

## Embedded build contract

Vite emits `dist/orbit-build.json` with the committed OpenAPI contract ID and a revision: a hash of the bundle, which it also writes into `index.html` as the `orbit-revision` meta tag (`NewVersionNotice` compares the two). The same source gives the same revision, so the image build stays cached when only docs or mobile change. The `orbit` binary embeds the complete `dist` directory (`apps/web/embed.go`, build tag `webdist`) and passes it to `app.Build`. `webapp.Verified` refuses to build the application router if the contract ID differs. Hashed assets use a one-year immutable cache policy; HTML and the manifest use `no-cache`.

`just api-check` regenerates the OpenAPI and TypeScript output twice for determinism and compares it with the committed output. `TestRoutesMatchOpenAPI` checks that the Go routes and `packages/api/src/generated/openapi.json` list the same operations.

## UI structure

Feature code lives under `apps/web/src/features`. Shared controls live under `components/ui`; global chrome lives under `components/shell`. Chat, DMs, task comments, attachments, markdown, emoji, and mentions share components rather than maintaining lookalikes.

The main responsive breakpoint is 899px. Desktop uses multi-pane layouts. Mobile uses a bottom dock and route-driven master/detail screens. The URL remains the source of truth where practical.
