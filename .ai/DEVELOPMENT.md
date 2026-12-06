# Development and operations

## Requirements

- Go 1.27 or later (the `go` line of `go.mod`)
- Bun 1.4.4 or later
- Just
- Docker only for OCI builds

## Setup and local development

```bash
just setup
just dev
```

Jean runs `./scripts/dev run`, which wraps `just dev` so that worktrees run in parallel: the main checkout keeps web 18888 and API 18080, each worktree gets its own port block (web `24000 + slot*10`, API +1) and its own SQLite database in `data/`, and the web port is published over Tailscale HTTPS when Tailscale runs. `./scripts/dev urls` lists all instances; `./scripts/dev teardown` frees a worktree's slot.

`just dev` starts Orbit at `http://127.0.0.1:8080` and Vite at `http://127.0.0.1:8888`. Vite proxies `/api`, `/mcp`, OAuth discovery, and OAuth protocol endpoints to the Go server. The backend public origin follows the web port for OAuth redirects. Vite updates frontend code with hot module replacement. A lightweight watcher (`scripts/dev-server-watch.sh`) rebuilds and restarts the Go server when a Go, SQL, JSON or `go.mod` file of the backend changes. It runs pending migrations and idempotent development seeding before each backend start, so schema changes do not require a manual restart. The recipe records and stops only its own child processes.

`just db-reset` is an explicit development-only destructive reset. `just seed` is idempotent and prints the local seed account credentials after creating a representative workspace, project, workflow, and task. Each seed run also turns on **Open registration**, so new accounts can be tried in development; a change in **Admin → Settings** lasts only until the next backend restart. When no mail server is set, the seed sets the local Mailpit (see [`AGENTS.md`](../AGENTS.md)).

The underlying commands are:

```bash
cd apps/web
bun install --frozen-lockfile
bun run dev -- --host 127.0.0.1 --port 8888 --strictPort

ORBIT_ENV=development ORBIT_APP_KEY=b3JiaXQtZGV2ZWxvcG1lbnQta2V5LW5vdC1zZWNyZXQ= go run ./server/cmd/orbit \
  --database data/development.sqlite \
  --attachments data/attachments \
  --backups backups \
  serve --listen 127.0.0.1:8080 --origin http://127.0.0.1:8888
```

The `justfile` sets a public development `ORBIT_APP_KEY` when none is set. To develop on Postgres, put `ORBIT_DATABASE_URL` in `.env.local` (see [`AGENTS.md`](../AGENTS.md) for the required database locale). `just dev` loads that file; `just db-reset` and `just seed` do not, so export the variables first.

## Verification commands

These commands run the full suite: run them only when the user asks for it. In a worktree, build only the tests
you need ([`AGENTS.md`](../AGENTS.md#server-code-and-tests)).

```bash
just test
just check
just e2e
```

`just check` runs the version check, the Vite production build, the `gofmt` check, `go vet`, all Go tests, frontend lint and tests, the mobile typecheck, the deterministic OpenAPI/client drift check (`just api-check`), and a Go build with the embedded web app (`-tags webdist`). `just e2e` uses isolated SQLite and storage paths and exercises the setup-to-task flow in Playwright.

Direct commands remain supported:

```bash
test -z "$(gofmt -l server)"
go vet ./server/...
go test ./server/...
ORBIT_TEST_POSTGRES_URL=postgres://orbit:orbit@127.0.0.1:15432/orbit go test ./server/...  # same suite on Postgres
cd apps/web && bun run lint && bun run test && bun run build
```

## Native production build

Build the frontend first because the Go build (`-tags webdist`) embeds `apps/web/dist`. `just build` does both:

```bash
just build
(umask 077 && openssl rand -base64 32 > /etc/orbit/app-key)  # once; keep a copy of this file off the server
export ORBIT_ENV=production \
  ORBIT_PUBLIC_ORIGIN=https://orbit.example.com \
  ORBIT_TRUSTED_PROXIES=127.0.0.1/32,::1/128 \
  ORBIT_APP_KEY_FILE=/etc/orbit/app-key
./target/release/orbit config check
./target/release/orbit config show
./target/release/orbit serve
```

Orbit reads its configuration only from `ORBIT_*` environment variables. For the full list and the defaults, see [Configuration](../docs/operations.md#configuration).

On a fresh database, the server prints one `Initial setup URL` to stderr. Open it in the browser, complete the Owner and workspace form, and store no copy of the token. If it expires before use, stop the server and run:

```bash
./target/release/orbit setup-token rotate
```

## OCI image

```bash
docker build -t orbit:milestone-1 .
docker run --rm orbit:milestone-1 --help
docker run --name orbit --restart unless-stopped \
  -p 127.0.0.1:8080:8080 \
  -e ORBIT_PUBLIC_ORIGIN=https://orbit.example.com \
  -e ORBIT_TRUSTED_PROXIES=127.0.0.1/32,172.17.0.1/32 \
  -e ORBIT_APP_KEY=<base64 key, see docs/operations.md> \
  -v orbit-data:/var/lib/orbit \
  -v "$PWD/backups:/var/backups/orbit" \
  orbit:milestone-1
```

The final Alpine image runs as numeric user and group 65532. It contains the static Orbit binary, Bash for operator diagnostics, CA certificates, timezone data, and empty mount points. The image sets `ORBIT_ENV=production`, binds to `0.0.0.0`, and keeps data in `/var/lib/orbit` and backups in `/var/backups/orbit`. Port 2525 is the inbound SMTP listener; it listens only with `ORBIT_MAIL_ENABLED=true` (see [Mail](../docs/operations.md#mail)). Do not use port 2525 for anything else. The image has no `ORBIT_TRUSTED_PROXIES` default: production does not start until it is set. List the reverse proxy addresses plus `127.0.0.1/32`, because the container healthcheck connects from loopback.

## Reverse proxy and Tailscale

Set `ORBIT_PUBLIC_ORIGIN` to the exact external HTTPS origin. Bind to `0.0.0.0` for a container or Tailscale-reachable interface, then restrict access with the host firewall. Add only the actual proxy network to `ORBIT_TRUSTED_PROXIES` (and `127.0.0.1/32` in the image, for its healthcheck). Never `0.0.0.0/0` or `::/0`: then anyone who reaches the port can fake their IP address and HTTPS, and Orbit logs a warning at startup and in `orbit config check`.

Prometheus metrics are disabled by default. To expose them on a private interface only, set `ORBIT_METRICS_LISTEN`, for example `127.0.0.1:9090`, and scrape `http://127.0.0.1:9090/metrics`. Never proxy this listener through the public site.

A local Caddy example:

```caddyfile
orbit.example.com {
    reverse_proxy 127.0.0.1:8080
}
```

For Tailscale Serve:

```bash
tailscale serve --bg --https=443 http://127.0.0.1:8080
```

Use the resulting `https://<host>.<tailnet>.ts.net` value as `ORBIT_PUBLIC_ORIGIN`. Keep Orbit bound to `127.0.0.1` when Tailscale Serve runs on the same host. Trust `127.0.0.1/32` and `::1/128`, not the whole tailnet, unless a separate tailnet proxy sends forwarding headers.

## Migration, backup, and restore

Inspect and run migrations while Orbit is stopped:

```bash
orbit migrate status
orbit migrate run
```

Startup runs the same forward-only migration gate automatically. A destructive migration requires a verified pre-migration backup before it runs.

Backup commands:

```bash
orbit backup create
orbit backup list
orbit backup list --pre-migration
orbit backup verify <backup-id>
```

Restore procedure:

1. Stop Orbit. Restore refuses a database owned by a running process.
2. Restore first backs up the current data and prints that backup's ID: restore it to undo the restore. If the database is too damaged to back up, restore stops; copy the data directory by hand and add `--no-safety-backup`.
3. Run `orbit backup verify <backup-id>`.
4. Run `orbit backup restore <backup-id>`. A snapshot restores only into the same kind of database (SQLite or Postgres) it came from.
5. Run `orbit migrate status`.
6. Start Orbit and check `/health/ready` before sending traffic.

Weekly full database integrity checks use a durable schedule (on Postgres this check only tests the connection). Backups are created manually from Settings or the backup CLI while Orbit is stopped. Upload and retention file mutations share the in-process backup pause. Orbit retains up to 24 snapshots from the last day, plus 7 daily and 4 weekly snapshot buckets when enough manual snapshots exist. Operators must copy backups off-host and protect their permissions.

## Invitations, recovery, and SMTP status

Workspace Owners and Admins can generate manual invitation links in `/settings/members`. SMTP invitation delivery remains deferred.

Password recovery requests use the server's bounded administrator-delivery boundary. Until an outbound provider is added, an operator can issue a 30-minute link while Orbit is stopped:

```bash
orbit recovery-link \
  --email user@example.com \
  --origin https://orbit.example.com
```

Share that URL through an authenticated channel. Do not put it in logs or tickets. Orbit has no inbound SMTP listener or mailbox persistence in milestone one.

## Health and shutdown

- `GET /health/live` proves the event loop responds.
- `GET /health/ready` checks migrations, database integrity (SQLite `quick_check`, Postgres connection check), writable storage, scheduler tables, and critical config.
- The optional private metrics listener exposes bounded, identifier-free Prometheus counters at `GET /metrics`.
- Send SIGINT or SIGTERM through the container runtime. Orbit stops accepting HTTP and stops new job claims immediately, then gives the combined HTTP and worker drain 30 seconds to finish.
