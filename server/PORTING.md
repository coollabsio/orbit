# Server guide

The server is Go: `server/cmd/orbit` (the CLI and `serve`) and `server/internal/<package>`. Read
[`docs/specs/2026-12-03-go-backend.md`](../docs/specs/2026-12-03-go-backend.md) for the contract. This guide shows
how the code is laid out and written. The example domain is teamspaces: [`internal/teamspaces`](internal/teamspaces).
The old Rust server is gone. Tag `v0.5.1` holds it for history.

## Layout and dependency order

A package imports only packages of its own layer or a lower one. `internal/app/layers_test.go` checks this rule
and fails on an import that goes up.

| Layer | Packages | What they hold |
|---|---|---|
| 0 | `platform/*` | config, db, id, timestamp, jsonx, jobs, files, secretbox, … (no Orbit domain) |
| 1 | `policy`, `collab/doc`, `mail` | pure rules: roles and permissions, document conversion, mail parsing, building and signing |
| 2 | `httpx`, `webapp` | HTTP core: handler, errors, decoding, router, platform middleware; the embedded web app |
| 3 | `hooks`, `audit`, `access`, `session`, `live`, `testdb` | what every domain shares: upcall hooks, audit rows, membership and project access, the signed-in user, live events |
| 4 | every other package: one per domain (`teamspaces`, `workspaces`, `tasks`, `pages`, …) | the store (SQL) and the routes of one domain |
| 5 | `app` | composition root: build, mount, serve |
| — | `cmd/orbit` | the CLI |

Go forbids import cycles, so shared code and upcalls follow two rules:

- **Code that everybody needs lives in layer 3.** For example, `access.Require` checks workspace and project
  access, and `audit.RecordMutation` writes the audit row of a mutation.
- **A call up goes through a hook.** A lower package calls a function variable in `internal/hooks`, and the
  higher package sets that variable in its mount. For example, teamspaces calls `hooks.RevalidateDocs(&workspaceID)`,
  and `audit` calls `hooks.CaptureTaskEvent`. Add a hook when you need one. Each hook has a do-nothing default.
- **A domain may import a domain** that does not import it back. If two domains need each other, move the shared
  part down to layer 3, or add a hook.

## Package of a domain

```
internal/teamspaces/
  store.go          // types, errors, Store methods, SQL
  routes.go         // Register, request bodies, handlers, problem()
  teamspaces_test.go
internal/app/mount_teamspaces.go   // adds the domain to the server
```

The mount file is the only file you add to `internal/app`. Each domain has its own mount file, so two changes
never edit the same file:

```go
func init() {
	register(func(m *Mount) error {
		teamspaces.Register(m.Router, m.Auth, teamspaces.NewStore(m.DB))
		return nil
	})
}
```

In your mount, set the hooks that your domain serves. `Mount` also gives the server's shared services and its
lifecycle hooks (`app.go` and `production.go` build and serve the app):

| Mount | Use it for |
|---|---|
| `m.Config`, `m.DB`, `m.Jobs` (enqueue), `m.Backups`, `m.ObjectStorage`, `m.BlobStore`, `m.Uploads` | one instance per server; never build your own (a backup pauses uploads through the shared coordinator) |
| `m.Job(kind, handler)` | the handler of a job kind; scheduled kinds use `maintenanceKind(name)` |
| `m.MaintenanceStep(WorkspaceRetention or ImportCleanup, failure, run)` | a step of a shared scheduled job; `failure` is the retryable text |
| `m.Startup(name, run)` | work before readiness; an error stops the start |
| `m.Service(name, run)` | a loop for the server's life; ending early, with or without an error, stops the server, so retry transient errors inside |
| `m.Background(name, run)` | one-off work at start that may fail |
| `m.OnShutdown(name, run)` | close sockets after the drain (it also runs after a drain timeout) |
| `m.BackupAlerts`, `m.SetupURL(url)`, `m.Wrap(middleware)`, `m.LargeUpload(...)` | admin alerts of scheduled backups, the printed setup URL, the billing guard, the Orbit archive upload |

`App` owns the schedules: it ensures all built-in ones (`production.go`) whether or not a handler exists. A kind
without a handler fails with "no handler is registered for this job kind" until its domain calls `m.Job`.

## Handler pattern

A handler is `func(c *httpx.Ctx) error`. It writes its response with `c.OK`, `c.Created`, `c.NoContent` or
`c.JSON`, or it returns an error:

```go
func (h *routes) create(c *httpx.Ctx) error {
	var body createBody
	if err := c.DecodeJSON(&body); err != nil { // 1. the extractors: query and body
		return err
	}
	workspaceID, actorID, err := h.scope(c) // 2. session (401), then path IDs (404)
	if err != nil {
		return err
	}
	name, err := validName(body.Name) // 3. field checks (422)
	if err != nil {
		return err
	}
	teamspace, err := h.store.Create(c.Context(), workspaceID, actorID, name, icon, c.RequestID(), timestamp.Now())
	if err != nil {
		return problem(err) // 4. store error -> problem
	}
	return c.Created(teamspace)
}
```

**Order matters.** Decode the query and the body first, and then authenticate. A malformed body is then a 400
even when the request has no session.

## Errors

- `httpx.NewError(status, code, title, detail)` makes a problem. When the response is written, the adapter fills
  in `instance` (the request path) and `request_id`. Use `.WithInstance(...)` only when a handler names a fixed
  instance.
- Helpers: `httpx.Validation(field)` (422, where `detail` is the field name), `httpx.VersionConflict(current)`
  (409 with `conflict.current`, `current_version` and `refresh`), `httpx.Internal(err)`, `httpx.InvalidFilter`,
  `httpx.RestoreConflict`, `.WithReason`, `.WithSizes`, `.WithOutboundID`, `.WithDetail`.
- An error that is not an `*httpx.Error` becomes the generic 500. Its text is logged with the request ID and is
  never sent to the client.
- A store returns sentinel errors (`ErrNotFound`, …) or typed errors (`*VersionConflictError`). The domain's
  `problem(err)` maps each one to its code, title and detail.
- `access.ErrNotFound` and `access.ErrForbidden` come from the shared checks. Map them in `problem(err)`.

## Request decoding

`c.DecodeJSON(&body)` rejects unknown fields:

| Field | Go field |
|---|---|
| required string | `Name string \`json:"name"\`` |
| optional string | `Icon *string \`json:"icon"\`` (absent or null → nil) |
| bool with a default | `Private bool \`json:"private" default:""\``. To set a default other than zero, fill the field before you call DecodeJSON |
| patch field (absent, null or a value) | `X httpx.Patch[T]` (`Set` false: absent; `Value` nil: null) |
| ID | `id.ID` (a value that is not a canonical UUIDv7 is a 400) |
| time | `timestamp.Millis` (RFC 3339 text) |

Unknown fields, a missing required field, `null` for a field that is not optional, a wrong type, trailing data
and a Content-Type that is not JSON all give 400 `invalid_request`. A body over the limit gives 413. These rules
apply to the top-level fields only. A nested struct rejects only unknown fields, so check its required fields in
the handler. `c.DecodeQuery(&q)` uses the same tags for query parameters, and also rejects a parameter that is
given twice.

Path IDs: `httpx.ParseID(c.Path("teamspace_id"), notFound())`. A path ID that does not parse gives the route's
own not-found problem.

## JSON rules

- Response bodies use `jsonx.Marshal`, through `c.JSON`. It writes no HTML escaping. Write JSON that you store in
  a column (`metadata_json`, settings) with `jsonx.Marshal` too.
- An optional field that is always present is a pointer without `omitempty`, so it encodes as `null`. An optional
  field that is left out when empty is a pointer with `omitempty`.
- Make a list non-nil (`Items: []Teamspace{}`), because a nil slice encodes as `null`, not `[]`.
- Enums: use a string type with constants. For tagged enums, write `MarshalJSON`.
- Numbers: use `int64` and `uint64` (decoding rejects negative values for `uint64`). IDs are `id.ID` (text). Times
  are `timestamp.Millis`: BIGINT milliseconds in the database, RFC 3339 with `.000Z` in JSON.
- Use `map[string]any` for free-form objects (for example, audit metadata and `conflict.current`): Go encodes
  map keys sorted. A Go struct encodes in field order.

## Database, transactions, write locks

- SQL uses `$1, $2, …` placeholders, flags as 0/1 `int64`, `db.Flag` for `EXISTS (…)`, and `db.NewSqlBuilder`
  for dynamic SQL. Bind `id.ID`, `*id.ID`, `timestamp.Millis` and `*string` directly, because they implement
  `driver.Valuer`. Scan into the same types (`&t.ProjectID` for a nullable ID).
- `db.Querier` is the pool, a `*sql.Tx` or a `*sql.Conn`. Shared checks such as `access.Require(ctx, q, …)` take
  a Querier, so they run inside your transaction.
- Pick the scope of a write transaction by the rules in [`AGENTS.md`](../AGENTS.md) and the
  [write-lock scopes](../docs/specs/2026-11-19-write-lock-scopes.md):

  ```go
  tx, err := s.db.ImmediateTransaction(ctx) // or WorkspaceTransaction(ctx, ws.String()), JobsTransaction(ctx)
  if err != nil {
  	return err
  }
  defer tx.Rollback()
  // … access check, reads, writes, audit.RecordMutation(ctx, tx, …)
  return tx.Commit()
  ```

- After a database error, do not continue in the same transaction, because on Postgres the transaction is
  already aborted. Do no network calls, sleeps or heavy work inside a write transaction.
- Call hooks such as `hooks.RevalidateDocs` after the commit.

## Shared building blocks

| Need | Use |
|---|---|
| The signed-in user | `session.Authenticator.Require(c)` / `.Request(r)`, `session.CookieMode` |
| Membership and access checks | `access.Actor`, `access.Require`, `access.RequirePermission`, `access.RequireProject`, `access.RequireTask`, `access.RequireManager` |
| Project visibility in SQL | `access.ScopeOf(actor).Project("x.project_id")`, `access.UserSeesProjectSQL` |
| Roles and permissions | `policy.*` |
| Audit rows | `audit.Record`, `audit.RecordMutation` |
| Field checks and path IDs | `httpx.Bounded`, `httpx.Text`, `httpx.Validation`, `httpx.ParseID` |
| IDs and times | `id.ID`, `timestamp.Millis` |

If you need a function in a package that you do not own, add it in that package, in a file with a name that tells
the reason (`zz_<topic>.go` is the habit), and say so in the change description.

## Routes and OpenAPI

```go
r.Handle("PATCH /api/v1/workspaces/{workspace_id}/teamspaces/{teamspace_id}", h.update)
```

- The pattern is Go's `net/http` pattern. A wildcard for the rest of the path is `{rest...}`. GET also answers
  HEAD. A path that is registered but called with another method answers 405 with `Allow`.
- Use `HandleUndocumented` for routes that are not in `openapi.json` (health, sockets, OAuth, MCP), and
  `HandleHTTP` for a plain `http.Handler` (websockets, streams).
- Go's mux panics on two patterns that overlap with neither more specific (`/a/{x}/b` and `/a/c/{y}`). If you hit
  this, register one pattern and branch inside the handler.
- The committed `packages/api/src/generated/openapi.json` is the contract. `orbit openapi --output <file>` writes
  it, and `just api` makes the web client from it. `TestRoutesMatchOpenAPI` (in `internal/app`) fails when a Go
  route is not in the document, or when an operation in the document is neither a Go route nor listed in
  `internal/app/openapi_pending.txt`. When you register routes, delete their lines from that file, or run
  `go test ./server/internal/app -run TestRoutesMatchOpenAPI -update-pending`.

## Tests

Write tests only for behavior that can break silently. Run them on both databases:

```go
func TestDeleteRules(t *testing.T) {
	testdb.EachBackend(t, func(t *testing.T, database *db.Database) {
		owner, member, base := setup(t, database) // testdb.User / Workspace / Member / Session
		…
	})
}
```

```
nice go test ./server/internal/teamspaces/
ORBIT_TEST_POSTGRES_URL=postgres://orbit:orbit@127.0.0.1:15432/orbit nice go test ./server/internal/teamspaces/
go test ./server/internal/app/   # layers and OpenAPI routes
```

Before you rely on a test, check that it fails: break the code on purpose, run the test, then restore the code.

## Running a build on the dev env

Build with `go build -tags webdist -o /tmp/orbit-go ./server/cmd/orbit`. The `webdist` tag embeds `apps/web/dist`.
Without the tag, a development server serves the API only, and a production server refuses to start.
`./scripts/dev run` builds `target/go/orbit` and restarts it when a Go, SQL or OpenAPI file changes.

## Go behavior to know

- Go escapes U+2028 and U+2029 in JSON strings. The decoded value is the same.
- Go's mux redirects paths that are not clean (`//`, `/./`) with 301.
- `DecodeJSON` keeps the last value of a duplicate key in a body.
- A Go handler cannot be stopped at the request timeout. The 408 is sent, the handler's context is cancelled,
  and the handler's late writes are dropped.

## Live events and the cluster

`internal/live` holds the live hub (layer 3). `internal/live/cluster` carries messages between the servers of one
Postgres database (layer 3 too, as a subpackage of `live`). Both are one value per open database:
`live.Of(m.DB)`, `cluster.Of(m.DB)`. `app/mount_live.go` joins the cluster before the server listens and closes
the live sockets (1012) at shutdown.

| Need | Go |
|---|---|
| The hub of a database | `live.Of(database)` / `live.Existing(database)` (nil when none) |
| Order of events in a workspace | `unlock, err := hub.WriteLock(ctx, workspaceID)`; `defer unlock()`. Take it before the transaction. |
| Publish events | `hub.Publish(ctx, workspaceID, []live.NewEvent{{Recipients: live.Users(a, b), Topic: "chat", Event: v}})` |
| Recipients | `live.Workspace()` / `live.WorkspaceExcept(ids...)` / `live.Users(ids...)` |
| A signal that is not kept for replay | `hub.Signal(workspaceID, recipients, topic, event)`, `hub.SignalUser(userID, activeOnly, topic, event)` |
| User status (`PUT /auth/status`) | `hub.SetStatus(userID, live.UserStatus{…})`; `live.DefaultStatus()` |
| Who is online | `hub.Online(workspaceID)` |
| End access checks now | `hub.RevalidateHere(&workspaceID)` (nil: every workspace) |

`Event` is any value that encodes to the event's JSON. The frame sorts its keys.

**Collab and the cluster.** `hooks.RevalidateDocs` is set by the collab package. It calls
`live.Existing(database).RevalidateHere(workspaceID)` (if non-nil), then its own revalidation, which sends
`{"type":"revalidate","workspace_id":…}` with kind `collab` (the live hub of the other servers listens to that
kind too). The collab hub plugs into the cluster like this:

```go
c := cluster.Of(database)
c.Subscribe(cluster.Subscriber{
	Kind:    cluster.KindCollab,
	Receive: func(ctx context.Context, server string, body json.RawMessage) { /* collab message JSON */ },
	Tick:    func(ctx context.Context) { /* catch up all rooms */ },
	Lost:    func(ctx context.Context) { /* catch up all rooms */ },
})
c.Send(cluster.KindCollab, collabMessage) // a value that encodes to the message JSON ({"type":"update",…})
```

`Send` drops the message when the member does not run (SQLite, tests) or the queue is full, and a message over
7,900 bytes. The storage settings (`hooks.StorageChanged`) use `cluster.KindStorageChanged` with a nil body, and a
`Subscriber` with `Receive`, `Tick` and `Lost` that reload them.

**Workspace events (`/events`).** `internal/realtime` serves
`GET /api/v1/workspaces/{workspace_id}/events?after=<sequence>`. Nothing publishes to it by hand: the database
trigger `audit_workspace_realtime` numbers each successful audit row that has a workspace (`realtime_sequences`)
and writes it to `outbox_events` in the same transaction. A write reaches the socket when it records its audit
row with `audit.Record` or `audit.RecordMutation` and commits; a rolled-back write or a failure row sends nothing.
The `resource_type` of the row sets the frame's flags: `workspace` or `membership` → `workspaces_changed`,
`user` → `profile_changed`, only `saved_view` → `views_only`, `github_pull` with metadata `{"pull":"owner/repo#n"}`
→ `github_pulls`. Each socket reads the table every second, so a write on another server reaches it without the
cluster. Access ends at once through `live.Hub.RevalidateHere` (`hooks.RevalidateDocs` calls it, and the cluster
does on the other servers); otherwise every 15 seconds.

## Calls

| Package | Holds |
|---|---|
| `calls` | the call settings (`instance_settings` and `ORBIT_CALLS_*`), ICE servers with TURN credentials, Admin → Calls |
| `calls/turn` | the built-in TURN server (`pion/turn`): REST credentials, relays in the port range, no private peers |
| `calls/sfu` | the SFU engine (Pion, ICE-lite, one UDP socket): rooms, peers, layers; no chat knowledge. `sfu.Of(db)` is the SFU this server runs, or nil |
| `chat` (`calls_*.go`) | calls, participants, signals, the sweeper, the `/sfu` route and `RunSfuService` (inbox, takeover, closing devices that left) |
| `push` (`calls.go`) | rings: VoIP pushes, FCM data messages, Web Push, decline tokens |

Chat rings through hooks that push sets: `chat.RingCall`, `chat.StopRing` and `chat.CheckRingToken`
(`push.HookCalls()` in `app/mount_push.go`). `app/mount_calls.go` runs the services `call sweeper`, `turn` (only
with an app key) and `call SFU`; each reads the call settings once at start.

## Account mail

`internal/mailer` sends account mail and holds its templates. Build one in your mount with
`mailer.New(m.DB, m.Config.AppKey, m.Config.HTTP.PublicOrigin, m.Config.Instance.SMTP)`.

| Need | Go |
|---|---|
| Send and wait | `m.Send(ctx, email)` (errors `ErrNotConfigured`, `ErrKey`, `*AddressError`, `*SMTPError`) |
| Send in the background | `m.SendLater(email)` |
| Is a mail server set | `m.Enabled(ctx)` |
| A link to the app | `m.Link(...)` |
| A recording mailer for tests | `mailer.Recording(db, origin)` → `(*Mailer, *Outbox)`; `outbox.Messages()` |
| Templates | `mailer.Recovery(to, url)`, `Registration`, `Invitation`, `EmailChange`, `EmailChanged`, `AdminRecovery`, `EmailSetByAdmin`, `TwoFactorReset`, `AdminAlert`, `ChatReport`, `ImportFinished`, `Test` |
| Check an address | `mailer.ValidAddress` |

## Mail transport

`app.MailTransport(m)` (`internal/app/mount_mailtransport.go`) builds, once per server, the parts of the mail
system: the store (`mailstore.Store`), `maildns.MailHostname`, the DNS lookup, the SMTP listener and its status
(`mailinbound`), the certificates (`mailcert`), provider intake and the image proxy. The mail routes
(`mount_mail.go`) take their parts from it. The mount registers `mail.send` (`mailsend.RunSendJob`),
`mail.dns_check`, `mail.certificate.renew`, the certificate reloader, and the listener when
`ORBIT_MAIL_ENABLED` is set (bound in a startup step, so a taken port stops the server).

- Outbound: `mailsend` (delivery, release and the provider adapters), `smtpclient` (the SMTP client).
- Inbound: `mailinbound` (listener, provider webhooks), `mailintake` (`SeedMail` makes the dev mail for the seed
  command).
- Mail routes: `mailroutes`. Parsing, building, DKIM and SPF/DMARC checks: `internal/mail`.

## API surfaces

| Package | What it holds |
|---|---|
| `apitokens` | API token scopes and principals, `Store.Authenticate`, `List`, `Create`, `Revoke`, the token routes |
| `tokenapi` | the rules behind the public API and MCP: `TokenApi`, `Authorize`, `Authorized`, the views |
| `publicapi` | the public REST API under `/api/public/v1` and its idempotency keys |
| `mcp` | the MCP endpoint and its tools (`tools_*.go`, registered in `init`) |
| `webhooks` | webhook subscriptions, deliveries and the event capture |

MCP and the public API call `tokenapi`. Do not write a second copy of a `TokenApi` method in `mcp`.

The public webhook routes (`/api/public/v1/workspaces/{workspace_id}/webhooks…`) reuse the handlers of
`internal/webhooks` (`mount_webhooks.go`):

```go
h := webhooks.NewHandlers(m.DB, m.Auth, (*[32]byte)(m.Config.AppKey), development) // holds no state: make your own
// Each handler is func(c *httpx.Ctx, token *apitokens.Principal) error. token nil: the session caller (web app).
// With a token: 403 insufficient_scope without webhooks:manage or for a service account, 404 webhook_not_found
// when {workspace_id} is not the token's workspace, then the creator's integrations.manage check (403
// webhook_manager_required). Pass the principal that the public API's bearer middleware resolved.
r.Handle("GET /api/public/v1/workspaces/{workspace_id}/webhooks", func(c *httpx.Ctx) error { return h.List(c, principal(c)) })
```

Handlers: `List`, `Create`, `Get`, `Update`, `Delete`, `RotateSecret`, `ListDeliveries`, `RetryDelivery`. The
path values must be named `workspace_id`, `webhook_id` and `delivery_id`. Response types: `Subscription`,
`Created`, `SigningSecret`, `Delivery`, `EventType`.

## Export and integrations

- `internal/workspaceexport` holds the archive format, `ExportMode`, `WorkspaceExportStatus`, the
  `export.workspace` job and the expiry step of `workspace.retention`. The Orbit import reads archives through this
  package's types; do not copy them. `mount_workspaceexport.go` sorts before `mount_workspaces.go`, so the expiry
  step runs before the workspaces step.
- `internal/backupitems` holds the `/api/v1/admin/backups/{backup_id}/workspaces…` routes. The other
  `/api/v1/admin/backups` routes are in `workspaces`.
- `internal/github` holds the GitHub API client, user tokens, pulls, reviews, notify and the demo data
  (`github.SeedDemo` for the seed command); `internal/integrations` holds the webhook, GitHub App manifest and
  Discord event routes.
- The CLI commands `config`, `attachments`, `db-reset`, `seed`, `db` and `migrate run --reset/--seed` are in
  `cmd/orbit/devdata.go` and `cmd/orbit/seed.go`. `cmd/orbit/clap.go` holds the command tree and prints the help
  texts and usage errors; add a new flag or subcommand there.

## Imports

Packages: `internal/notion`, `internal/obsidian`, `internal/orbitimport`, and the shared `internal/taskimport` and
`internal/importnotice`. Mounts: `app/mount_notion.go`, `app/mount_obsidian.go`, `app/mount_orbitimport.go`,
`app/mount_taskimports.go`.

- **Import notices.** Notion and Obsidian call `hooks.ImportRunEnded(ctx, source, importID)` after every job run.
  `mount_taskimports.go` sets the hook to `importnotice.Notices.AfterRun`.
- **Helpers Obsidian and Orbit share with Notion:** `notion.Clamp`, `notion.CutToSize`, `notion.TruncationNote`,
  `notion.SanitizeFileName` (`notion/shared.go`, `notion/files.go`).
- **Archive store.** `obsidian` holds the archive store (`ArchiveStore`, `LocalArchive`, `Location`) and the zip
  safety checks; `orbitimport` imports them.
- **Workspace export format.** `orbitimport/model.go` reads the archive that `workspaceexport` writes (format
  `orbit-workspace-export`, version 1). The reader ignores unknown fields and defaults missing ones. The tests in
  `orbitimport/testdata` import a stored archive.
- **Cleanup.** The `notion.cleanup` job runs the steps of Notion, Obsidian and Orbit. Steps run in mount-file order.

`taskimport` imports `tasks`, `attachments` and `collab/doc/pulldown`, never `notion`, so `notion` may import it. It
holds the code that all task importers share:

| Need | Go |
|---|---|
| Job kind of an importer | `taskimport.JobKind(name)` |
| Run state | `taskimport.RunOf(jobContext)` (`LastAttempt`); cancel is the handler's `ctx` |
| Failures | `*taskimport.Failure{Kind, Message}`; kinds `Interrupted`, `Item`, `Fatal`, `Transient` (`ItemFailure`, `FatalFailure`, `TransientFailure`); `taskimport.FailureOf(err)` keeps a `*Failure` and maps the tasks errors |
| Stop check | `taskimport.Stopped(ctx)` |
| Write access | `taskimport.EnsureWritable(ctx, ws)` (calls `hooks.WriteAccess`) |
| Members and statuses | `MemberEmails`, `MemberNames`, `ProjectStatuses` (take a `db.Querier`), `ColumnCategory`, `CategoryColor`, `ColumnStatuses` |
| Reuse of earlier imports | `Tables`, `ReuseEarlierProjects(ctx, tx, …)`, `ReuseEarlierTasks` |
| Projects, labels, milestones | `NewProject`, `EnsureProject`, `ProjectKeyBase`, `FindOrCreateLabel`, `FindOrCreateMilestone`, `NameOr` |
| Attachments | `AttachOnce` (with `attachments.Store.TaskFiles`), `AttachmentURL` |
| Text helpers | `WithSourceDetails`, `EscapeMarkdown`, `MarkdownLinks`, `RewriteLinks`, `MentionsAny`, `DispositionFileName`, `Clamp`, `TrimSpace` |
| Rate limits | `PerSecond(rps)` (`Acquire(ctx)`, `Waiting`, `Pause`), `Backoff`, `ParseRetryAfter`, `Sleep(ctx, d)` |
| Dates | `ParseDateMillis`, `ParseInstantMillis`, `DisplayInstant` |

Development only: `ORBIT_DEV_IMPORT_MOCK=<port>` points the Linear, Asana and Trello clients at
`server/tools/importmock` on that port (`taskimport.DevMockPort`). The mock serves the fakes the import tests use
(`linear/linearfake`, `asana/asanafake`, `trello/trellofake`); their keys are `lin_api_good`, `2/1200/1234:good` and
`trellokey1` / `trellotoken1`.

## OAuth for MCP

`internal/oauth` holds the OAuth routes (`mount_workspaces_oauth.go` registers them and the OAuth client pruning
step of `workspace.retention`). MCP verifies a bearer token with it:

```go
o := oauth.New(m.DB, m.Config.HTTP.PublicOrigin) // holds no state: make your own in the MCP mount
principals, err := o.Authenticate(ctx, token)   // []*apitokens.Principal; nil (no error) when no live grant is left
challenge := o.Challenge()                       // the WWW-Authenticate value of a 401
```

An error is a database error: answer it as MCP answers a server error.
